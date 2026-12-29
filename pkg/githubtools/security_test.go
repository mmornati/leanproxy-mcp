package githubtools

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v62/github"
	"github.com/mmornati/leanproxy-mcp/pkg/ratelimit"
)

// recordingServer is a stand-in for api.github.com that records every
// request it receives and answers with canned JSON.
type recordingServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string // "METHOD request-uri"
	bodies   []string
}

func newRecordingServer(t *testing.T) *recordingServer {
	t.Helper()
	rs := &recordingServer{}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rs.mu.Lock()
		rs.requests = append(rs.requests, r.Method+" "+r.RequestURI)
		rs.bodies = append(rs.bodies, string(body))
		rs.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/repos"):
			_, _ = w.Write([]byte(`[{"name":"r","full_name":"o/r"}]`))
		default:
			_, _ = w.Write([]byte(`{"number":7,"title":"t","state":"open"}`))
		}
	}))
	t.Cleanup(rs.Close)
	return rs
}

func (rs *recordingServer) seen() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]string(nil), rs.requests...)
}

// clientFor returns an authenticated GitHubClient whose API base is the fake
// server, exactly as CallTool would use it.
func clientFor(t *testing.T, rs *recordingServer) *GitHubClient {
	t.Helper()
	gh := github.NewClient(&http.Client{Timeout: 5 * time.Second})
	base, err := url.Parse(rs.URL + "/")
	if err != nil {
		t.Fatalf("parse base URL: %v", err)
	}
	gh.BaseURL = base
	return &GitHubClient{
		client:      gh,
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		rateLimiter: ratelimit.NewTokenBucket(rateLimitCapacity, rateLimitInterval),
	}
}

func mustJSON(t *testing.T, v interface{}) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

var hostileOwners = []string{
	"../user",         // -> GET /user/repos: the token owner's private repositories
	"o/../../user",    // same, through an extra segment
	"octocat/repos?x", // truncates the path
	"octo cat",
	"octo%2Fcat",
	"octocat#",
	"-leading-hyphen",
	".",
	"..",
	strings.Repeat("a", 40),
	"oct\x00cat",
	"octocat\n",
}

var hostileRepos = []string{
	"r/merges?",       // create_pr -> POST /repos/o/r/merges?/pulls: a direct merge
	"r/git/refs#",     // create_pr -> POST /repos/o/r/git/refs
	"../../user/keys", // climbs out of /repos entirely
	"r?state=closed",
	"r#frag",
	"r%2F..",
	"r name",
	".",
	"..",
	"",
	strings.Repeat("r", 101),
	"r\r\nX-Injected: 1",
}

func TestCreatePR_HostileOwnerRepoNeverReachesGitHub(t *testing.T) {
	rs := newRecordingServer(t)
	client := clientFor(t, rs)

	call := func(owner, repo string) error {
		_, err := client.CallTool(context.Background(), toolCreatePR, mustJSON(t, map[string]string{
			"owner": owner, "repo": repo, "title": "t", "head": "feature", "base": "main",
		}))
		return err
	}

	for _, repo := range hostileRepos {
		if err := call("o", repo); err == nil {
			t.Errorf("create_pr accepted hostile repo %q", repo)
		}
	}
	for _, owner := range hostileOwners {
		if err := call(owner, "r"); err == nil {
			t.Errorf("create_pr accepted hostile owner %q", owner)
		}
	}
	if got := rs.seen(); len(got) != 0 {
		t.Fatalf("hostile values reached the server: %q", got)
	}

	// The same handler still works for an ordinary repository, and hits
	// exactly the pull-request endpoint.
	if err := call("o", "r"); err != nil {
		t.Fatalf("create_pr with a valid owner/repo failed: %v", err)
	}
	if got := rs.seen(); len(got) != 1 || got[0] != "POST /repos/o/r/pulls" {
		t.Fatalf("requests = %q, want exactly [POST /repos/o/r/pulls]", got)
	}
}

func TestGetIssue_HostileOwnerRepoNeverReachesGitHub(t *testing.T) {
	rs := newRecordingServer(t)
	client := clientFor(t, rs)

	call := func(owner, repo string) error {
		_, err := client.CallTool(context.Background(), toolGetIssue, mustJSON(t, map[string]interface{}{
			"owner": owner, "repo": repo, "issue_number": 7,
		}))
		return err
	}

	for _, repo := range hostileRepos {
		if err := call("o", repo); err == nil {
			t.Errorf("get_issue accepted hostile repo %q", repo)
		}
	}
	for _, owner := range hostileOwners {
		if err := call(owner, "r"); err == nil {
			t.Errorf("get_issue accepted hostile owner %q", owner)
		}
	}
	if got := rs.seen(); len(got) != 0 {
		t.Fatalf("hostile values reached the server: %q", got)
	}

	if err := call("o", "r"); err != nil {
		t.Fatalf("get_issue with a valid owner/repo failed: %v", err)
	}
	if got := rs.seen(); len(got) != 1 || got[0] != "GET /repos/o/r/issues/7" {
		t.Fatalf("requests = %q, want exactly [GET /repos/o/r/issues/7]", got)
	}
}

func TestListRepos_HostileOwnerNeverReachesGitHub(t *testing.T) {
	rs := newRecordingServer(t)
	client := clientFor(t, rs)

	for _, owner := range hostileOwners {
		_, err := client.CallTool(context.Background(), toolListRepos, mustJSON(t, map[string]string{"owner": owner}))
		if err == nil {
			t.Errorf("list_repos accepted hostile owner %q", owner)
		}
	}
	_, err := client.CallTool(context.Background(), toolListRepos, mustJSON(t, map[string]string{
		"owner": "octocat", "type": "all&affiliation=owner",
	}))
	if err == nil {
		t.Error("list_repos accepted a 'type' outside the documented values")
	}
	if got := rs.seen(); len(got) != 0 {
		t.Fatalf("hostile values reached the server: %q", got)
	}

	_, err = client.CallTool(context.Background(), toolListRepos, mustJSON(t, map[string]interface{}{
		"owner": "octo-cat_corp", "type": "all", "per_page": 5,
	}))
	if err != nil {
		t.Fatalf("list_repos with a valid owner failed: %v", err)
	}
	if got := rs.seen(); len(got) != 1 || got[0] != "GET /users/octo-cat_corp/repos?per_page=5&type=all" {
		t.Fatalf("requests = %q, want exactly [GET /users/octo-cat_corp/repos?per_page=5&type=all]", got)
	}
}

// Branch names travel in the JSON body, never in the URL, so a hostile head
// or base cannot change which endpoint is called.
func TestCreatePR_BranchNamesStayInTheBody(t *testing.T) {
	rs := newRecordingServer(t)
	client := clientFor(t, rs)

	_, err := client.CallTool(context.Background(), toolCreatePR, mustJSON(t, map[string]string{
		"owner": "o", "repo": "r", "title": "t", "head": "evil/../../merges?x=1#", "base": "main/../x",
	}))
	if err != nil {
		t.Fatalf("create_pr failed: %v", err)
	}
	if got := rs.seen(); len(got) != 1 || got[0] != "POST /repos/o/r/pulls" {
		t.Fatalf("requests = %q, want exactly [POST /repos/o/r/pulls]", got)
	}
	rs.mu.Lock()
	body := rs.bodies[0]
	rs.mu.Unlock()
	var sent map[string]interface{}
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatalf("request body is not JSON: %v", err)
	}
	if sent["head"] != "evil/../../merges?x=1#" || sent["base"] != "main/../x" {
		t.Errorf("branch names were altered in transit: %v", sent)
	}
}

func TestValidateOwnerRepo_AcceptsRealNames(t *testing.T) {
	valid := []struct{ owner, repo string }{
		{"mmornati", "leanproxy-mcp"},
		{"a", "a"},
		{"0x", ".github"},
		{"octo-cat", "repo.with.dots"},
		{"octocat_corp", "under_score"},
		{strings.Repeat("a", 39), strings.Repeat("r", 100)},
		{"o", "..."},
	}
	for _, v := range valid {
		if err := validateOwnerRepo(v.owner, v.repo); err != nil {
			t.Errorf("validateOwnerRepo(%q, %q) = %v, want nil", v.owner, v.repo, err)
		}
	}
}

func TestNewGitHubClient_HasHTTPTimeout(t *testing.T) {
	for _, token := range []string{"", "test-token"} {
		t.Setenv("GITHUB_TOKEN", token)
		c := NewGitHubClient(slog.New(slog.NewTextHandler(io.Discard, nil)))
		if got := c.client.Client().Timeout; got != httpTimeout {
			t.Errorf("token=%q: HTTP client timeout = %v, want %v", token, got, httpTimeout)
		}
	}
}

// A server that accepts the request and then never answers must not hold a
// call open: the client timeout ends it.
func TestHTTPTimeout_StalledServerDoesNotHang(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)

	gh := github.NewClient(&http.Client{Timeout: 100 * time.Millisecond})
	base, _ := url.Parse(srv.URL + "/")
	gh.BaseURL = base

	done := make(chan error, 1)
	go func() {
		_, err := handleGetIssue(context.Background(), gh, json.RawMessage(`{"owner":"o","repo":"r","issue_number":1}`))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected a timeout error from a stalled server")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("call against a stalled server did not time out")
	}
}
