package streamhttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
)

const rawInit = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

func (ts *testServer) challenge(t *testing.T, method, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+ts.srv.Addr()+ChallengePath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// The listener proves it knows the token, to a client that sends none.
func TestChallengeProvesKnowledgeOfTheToken(t *testing.T) {
	ts := startServer(t, nil)
	nonce := make([]byte, ChallengeNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	body := `{"nonce":"` + base64.RawURLEncoding.EncodeToString(nonce) + `"}`
	resp := ts.challenge(t, http.MethodPost, body, nil)
	out := expectStatus(t, resp, http.StatusOK)
	var answer struct {
		Proof string `json:"proof"`
	}
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatal(err)
	}
	got, _ := hex.DecodeString(answer.Proof)
	_, port, _ := net.SplitHostPort(ts.srv.Addr())
	if !hmac.Equal(got, Proof(testToken, port, nonce)) {
		t.Fatalf("proof %q is not the HMAC of the nonce under the token", answer.Proof)
	}
	if hmac.Equal(got, Proof(testToken, "1", nonce)) || hmac.Equal(got, Proof("another-token-0123456789", port, nonce)) {
		t.Fatal("the proof does not depend on the port and the token")
	}
	if strings.Contains(out, testToken) {
		t.Fatal("the answer discloses the token")
	}

	expectStatus(t, ts.challenge(t, http.MethodGet, "", nil), http.StatusMethodNotAllowed)
	expectStatus(t, ts.challenge(t, http.MethodPost, `{"nonce":"c2hvcnQ"}`, nil), http.StatusBadRequest)
	expectStatus(t, ts.challenge(t, http.MethodPost, `not json`, nil), http.StatusBadRequest)
	// The Host and Origin checks still apply.
	expectStatus(t, ts.challenge(t, http.MethodPost, body, map[string]string{"Host": "evil.example"}), http.StatusForbidden)
	expectStatus(t, ts.challenge(t, http.MethodPost, body, map[string]string{"Origin": "https://evil.example"}), http.StatusForbidden)
	// And the MCP endpoint still needs the token.
	expectStatus(t, ts.request(http.MethodPost, "", rawInit, map[string]string{"Authorization": ""}), http.StatusUnauthorized)

	// A gateway without a token has nothing to prove.
	open := startServer(t, func(o *Options) { o.Token = "" })
	expectStatus(t, open.challenge(t, http.MethodPost, body, nil), http.StatusNotFound)
}

// CloseIfIdle and the admission of a session are one decision.
func TestCloseIfIdleIsAtomicWithInitialize(t *testing.T) {
	ts := startServer(t, nil)
	sid := ts.initialize("2025-11-25", `{}`)
	if ts.srv.CloseIfIdle() {
		t.Fatal("closed with a session open")
	}
	// Still accepting.
	other := ts.initialize("2025-11-25", `{}`)
	expectStatus(t, ts.request(http.MethodDelete, sid, "", nil), http.StatusNoContent)
	expectStatus(t, ts.request(http.MethodDelete, other, "", nil), http.StatusNoContent)
	if !ts.srv.CloseIfIdle() {
		t.Fatal("not closed with no session")
	}
	// From that instant an initialize is refused, never accepted and cut.
	resp := ts.request(http.MethodPost, "", rawInit, nil)
	body := expectStatus(t, resp, http.StatusServiceUnavailable)
	if resp.Header.Get(HeaderSessionID) != "" || !strings.Contains(body, "shutting down") {
		t.Fatalf("initialize after CloseIfIdle: %s", body)
	}
	if n := ts.srv.SessionCount(); n != 0 {
		t.Fatalf("%d sessions", n)
	}
}

// Many initializes racing CloseIfIdle: every one either has a session that
// CloseIfIdle saw, or got 503.
func TestCloseIfIdleRace(t *testing.T) {
	// One connection per request: a spare idle connection of the shared
	// client would only slow the servers' shutdown down.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for round := 0; round < 20; round++ {
		ts := startServer(t, nil)
		var wg sync.WaitGroup
		got := make([]int, 8)
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, _ := http.NewRequest(http.MethodPost, ts.url, strings.NewReader(rawInit))
				req.Header.Set("Authorization", "Bearer "+testToken)
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				_ = readBody(t, resp)
				got[i] = resp.StatusCode
			}()
		}
		closed := ts.srv.CloseIfIdle()
		wg.Wait()
		accepted := 0
		for _, code := range got {
			if code == http.StatusOK {
				accepted++
			}
		}
		if closed && accepted != 0 {
			t.Fatalf("closed as idle, yet %d initialize(s) were accepted", accepted)
		}
	}
}

type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}
func (l *logCapture) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// A panicking handler answers an internal error, is logged at Error and
// gives its concurrency slot back.
func TestHandlerPanicIsReportedAndReleasesItsSlot(t *testing.T) {
	logs := &logCapture{}
	ts := startServer(t, func(o *Options) {
		o.MaxConcurrent = 1
		o.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelError}))
	})
	sid := ts.initialize("2025-03-26", `{}`)
	boom := func(_ context.Context, req *mcp.Request) {
		if req.Method == "boom" {
			panic("kaboom")
		}
	}
	ts.h.before.Store(&boom)
	for i := 0; i < 3; i++ {
		body := expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":9,"method":"boom"}`, nil), http.StatusOK)
		if !strings.Contains(body, `"code":-32603`) || !strings.Contains(body, `"id":9`) || strings.Contains(body, "kaboom") {
			t.Fatalf("panic answered with %s", body)
		}
	}
	// With one slot, a leaked one would block this forever.
	expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, nil), http.StatusOK)
	// In a batch, the other requests are still answered.
	body := expectStatus(t, ts.request(http.MethodPost, sid, `[{"jsonrpc":"2.0","id":10,"method":"boom"},{"jsonrpc":"2.0","id":11,"method":"ping"}]`, nil), http.StatusOK)
	if !strings.Contains(body, `"id":10`) || !strings.Contains(body, `"id":11`) {
		t.Fatalf("batch = %s", body)
	}
	// A panicking notification does not take the POST down either.
	expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","method":"boom"}`, nil), http.StatusAccepted)
	out := logs.String()
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "kaboom") || !strings.Contains(out, "robustness_test.go") {
		t.Fatalf("the panic was not logged at Error with its stack:\n%s", out)
	}
}

// rawPost sends only the headers of a POST announcing a body of size
// bytes, and returns the status the server answers without having
// received any of it.
func rawPost(t *testing.T, ts *testServer, sid string, size int64) int {
	t.Helper()
	conn, err := net.DialTimeout("tcp", ts.srv.Addr(), testWait)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(testWait))
	fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n", DefaultEndpoint, ts.srv.Addr(), testToken, size)
	if sid != "" {
		fmt.Fprintf(conn, "%s: %s\r\n", HeaderSessionID, sid)
	}
	fmt.Fprint(conn, "\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer before the body was sent: %v", err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// The body of a request that cannot be served is never read.
func TestBodyIsNotReadForAnUnknownSession(t *testing.T) {
	ts := startServer(t, nil)
	if code := rawPost(t, ts, "no-such-session", 32<<20); code != http.StatusNotFound {
		t.Fatalf("unknown session: status %d before the body, want 404", code)
	}
	// Without a session only an initialize is possible: no large body.
	if code := rawPost(t, ts, "", 32<<20); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("no session: status %d before the body, want 413", code)
	}
	if code := rawPost(t, ts, "no-such-session", DefaultMaxBodyBytes+1); code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", code)
	}
}

// Large bodies are read a few at a time; small requests are not affected.
func TestLargeBodiesAreBounded(t *testing.T) {
	ts := startServer(t, func(o *Options) { o.ReadTimeout = 300 * time.Millisecond })
	sid := ts.initialize("2025-11-25", `{}`)
	for i := 0; i < largeBodySlots; i++ {
		ts.srv.bodySem <- struct{}{}
	}
	big := `{"jsonrpc":"2.0","id":3,"method":"ping","params":{"pad":"` + strings.Repeat("x", smallBodyBytes) + `"}}`
	resp := ts.request(http.MethodPost, sid, big, nil)
	expectStatus(t, resp, http.StatusServiceUnavailable)
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("503 without Retry-After")
	}
	expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":4,"method":"ping"}`, nil), http.StatusOK)
	for i := 0; i < largeBodySlots; i++ {
		<-ts.srv.bodySem
	}
	expectStatus(t, ts.request(http.MethodPost, sid, big, nil), http.StatusOK)
	if len(ts.srv.bodySem) != 0 {
		t.Fatal("a large-body slot was not released")
	}
}

// A cancellation in the same POST as a slow notification is applied first.
func TestCancellationDoesNotWaitForANotificationHandler(t *testing.T) {
	ts := startServer(t, nil)
	sid := ts.initialize("2025-03-26", `{}`)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	slow := func(_ context.Context, req *mcp.Request) {
		if req.Method == "notifications/slow" {
			entered <- struct{}{}
			<-release
		}
	}
	ts.h.before.Store(&slow)
	go func() {
		_ = readBody(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":"h1","method":"tools/call","params":{"name":"invoke_tool","arguments":{"server":"docs","tool":"hang"}}}`, nil))
	}()
	deadline := time.Now().Add(testWait)
	for ts.up.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = readBody(t, ts.request(http.MethodPost, sid, `[{"jsonrpc":"2.0","method":"notifications/slow"},{"jsonrpc":"2.0","method":"`+mcp.NotificationCancelled+`","params":{"requestId":"h1"}}]`, nil))
	}()
	select {
	case <-ts.up.canceled:
	case <-time.After(testWait):
		t.Fatal("the cancellation waited for the notification handler")
	}
	select {
	case <-entered:
	case <-time.After(testWait):
		t.Fatal("the notification never ran")
	}
	close(release)
	<-done
}

// A client opening sessions in a loop evicts the sessions it left unused,
// not the idle session of a client that works.
func TestInitializeFloodEvictsItsOwnUnusedSessions(t *testing.T) {
	ts := startServer(t, func(o *Options) {
		o.MaxSessions = 3
		o.SessionIdleTimeout = time.Hour
	})
	ping := `{"jsonrpc":"2.0","id":2,"method":"ping"}`
	real := ts.initialize("2025-11-25", `{}`)
	expectStatus(t, ts.request(http.MethodPost, real, ping, nil), http.StatusOK)
	time.Sleep(5 * time.Millisecond)
	// The flood: initialize, never anything else. Every one of them is more
	// recently active than the real session.
	var last string
	for i := 0; i < 20; i++ {
		resp := ts.request(http.MethodPost, "", rawInit, nil)
		expectStatus(t, resp, http.StatusOK)
		last = resp.Header.Get(HeaderSessionID)
	}
	if n := ts.srv.SessionCount(); n != 3 {
		t.Fatalf("%d sessions open, want 3", n)
	}
	expectStatus(t, ts.request(http.MethodPost, real, ping, nil), http.StatusOK)
	expectStatus(t, ts.request(http.MethodPost, last, ping, nil), http.StatusOK)
}
