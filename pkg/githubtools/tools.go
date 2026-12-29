package githubtools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"time"

	"github.com/google/go-github/v62/github"
	"github.com/mmornati/leanproxy-mcp/pkg/ratelimit"
	"golang.org/x/oauth2"
)

const (
	toolListRepos = "list_repos"
	toolGetIssue  = "get_issue"
	toolCreatePR  = "create_pr"

	rateLimitCapacity = 5000
	rateLimitInterval = 1 * time.Hour

	// httpTimeout bounds one GitHub API round trip, including reading the
	// response body. Without it a stalled connection would hold a tool call
	// (and the stdio loop behind it) open indefinitely.
	httpTimeout = 30 * time.Second
)

// ownerPattern and repoPattern describe what GitHub itself accepts for an
// account login and a repository name. go-github builds request paths with
// fmt.Sprintf("repos/%v/%v/...") and does not escape them, so anything outside
// these sets ("/", "?", "#", "..", "%") would let a caller rewrite the request
// path: "r/merges?" as a repo turns "create a pull request" into "merge", and
// "../user" as an owner lists the token owner's private repositories.
//
// The owner set is GitHub's login rule (alphanumerics and hyphens, at most 39
// characters) plus "_", which Enterprise Managed User logins contain.
var (
	ownerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,38}$`)
	repoPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// repoListTypes are the values list_repos has always advertised for "type".
// The value travels as a query parameter, which go-github does escape, so
// this is input hygiene rather than the injection boundary.
var repoListTypes = map[string]bool{
	"":        true,
	"all":     true,
	"owner":   true,
	"public":  true,
	"private": true,
	"forks":   true,
	"sources": true,
	"member":  true,
}

// validateOwner rejects anything that is not a plain GitHub login. Every
// handler must pass an owner through it before handing it to go-github.
func validateOwner(owner string) error {
	if owner == "" {
		return fmt.Errorf("'owner' is required")
	}
	if !ownerPattern.MatchString(owner) {
		return fmt.Errorf("invalid 'owner': must be a GitHub user or organization login (letters, digits, '-' or '_', at most 39 characters)")
	}
	return nil
}

// validateRepo rejects anything that is not a plain repository name. Every
// handler must pass a repo through it before handing it to go-github.
func validateRepo(repo string) error {
	if repo == "" {
		return fmt.Errorf("'repo' is required")
	}
	if repo == "." || repo == ".." || !repoPattern.MatchString(repo) {
		return fmt.Errorf("invalid 'repo': must be a repository name (letters, digits, '.', '-' or '_', at most 100 characters), not a path")
	}
	return nil
}

// validateOwnerRepo is the single entry point for handlers that address a
// repository.
func validateOwnerRepo(owner, repo string) error {
	if err := validateOwner(owner); err != nil {
		return err
	}
	return validateRepo(repo)
}

type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type ToolHandler func(ctx context.Context, client *github.Client, args json.RawMessage) (interface{}, error)

var githubTools = make(map[string]ToolHandler)

func init() {
	githubTools[toolListRepos] = handleListRepos
	githubTools[toolGetIssue] = handleGetIssue
	githubTools[toolCreatePR] = handleCreatePR
}

type GitHubClient struct {
	client      *github.Client
	logger      *slog.Logger
	rateLimiter *ratelimit.TokenBucket
	readOnly    bool
}

func NewGitHubClient(logger *slog.Logger) *GitHubClient {
	token := os.Getenv("GITHUB_TOKEN")
	readOnly := token == ""
	rl := ratelimit.NewTokenBucket(rateLimitCapacity, rateLimitInterval)

	if readOnly {
		logger.Warn("GITHUB_TOKEN not set — operating in read-only public mode", "rate_limit", rateLimitCapacity)
		client := github.NewClient(&http.Client{Timeout: httpTimeout})
		return &GitHubClient{
			client:      client,
			logger:      logger,
			rateLimiter: rl,
			readOnly:    true,
		}
	}

	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})
	tc := oauth2.NewClient(context.Background(), ts)
	tc.Timeout = httpTimeout
	client := github.NewClient(tc)

	logger.Info("GitHub client initialized with token", "rate_limit", rateLimitCapacity)
	return &GitHubClient{
		client:      client,
		logger:      logger,
		rateLimiter: rl,
		readOnly:    false,
	}
}

func (c *GitHubClient) GetTools() []ToolDefinition {
	tools := []ToolDefinition{
		{
			Name:        toolListRepos,
			Description: "List repositories for a user or organization. Requires 'owner' argument. When GITHUB_TOKEN is not set, only public repositories are returned.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"owner": {"type": "string", "description": "GitHub username or organization name"},
					"type": {"type": "string", "description": "Repository type: all, owner, public, private, forks, sources, member (default: owner)"},
					"per_page": {"type": "integer", "description": "Results per page (max 100, default 30)"}
				},
				"required": ["owner"]
			}`),
		},
		{
			Name:        toolGetIssue,
			Description: "Get details of a specific GitHub issue. Requires 'owner', 'repo', and 'issue_number'.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"owner": {"type": "string", "description": "Repository owner (user or organization)"},
					"repo": {"type": "string", "description": "Repository name"},
					"issue_number": {"type": "integer", "description": "Issue number"}
				},
				"required": ["owner", "repo", "issue_number"]
			}`),
		},
	}

	if !c.readOnly {
		tools = append(tools, ToolDefinition{
			Name:        toolCreatePR,
			Description: "Create a pull request on a GitHub repository. Requires 'owner', 'repo', 'title', 'head', and 'base'.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"owner": {"type": "string", "description": "Repository owner (user or organization)"},
					"repo": {"type": "string", "description": "Repository name"},
					"title": {"type": "string", "description": "Pull request title"},
					"head": {"type": "string", "description": "The name of the branch where changes are implemented"},
					"base": {"type": "string", "description": "The name of the branch you want the changes pulled into"},
					"body": {"type": "string", "description": "Pull request body/description"}
				},
				"required": ["owner", "repo", "title", "head", "base"]
			}`),
		})
	}

	return tools
}

func (c *GitHubClient) IsReadOnly() bool {
	return c.readOnly
}

func (c *GitHubClient) GetRateLimiter() *ratelimit.TokenBucket {
	return c.rateLimiter
}

func (c *GitHubClient) CallTool(ctx context.Context, name string, args json.RawMessage) (interface{}, error) {
	info := c.rateLimiter.AllowWithInfo()
	if !info.Allowed {
		fmt.Fprintf(os.Stderr, "WARN: GitHub API rate limit exhausted — resets at %s\n", info.ResetAt.Format(time.RFC3339))
		return nil, &ratelimit.RateLimitError{
			Remaining: info.Remaining,
			ResetAt:   info.ResetAt,
		}
	}

	handler, ok := githubTools[name]
	if !ok {
		return nil, fmt.Errorf("unknown tool: %s", name)
	}

	if name == toolCreatePR && c.readOnly {
		return nil, fmt.Errorf("tool %q is not available in read-only mode (GITHUB_TOKEN not set)", name)
	}

	return handler(ctx, c.client, args)
}

type RepoResult struct {
	Name        string `json:"name"`
	FullName    string `json:"full_name"`
	Description string `json:"description"`
	URL         string `json:"url"`
	Private     bool   `json:"private"`
	Fork        bool   `json:"fork"`
	Stars       int    `json:"stars"`
	Language    string `json:"language"`
}

type IssueResult struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Body      string `json:"body"`
	User      string `json:"user"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	URL       string `json:"url"`
}

type PRArgs struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	Title string `json:"title"`
	Head  string `json:"head"`
	Base  string `json:"base"`
	Body  string `json:"body,omitempty"`
}

type PRResult struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	State   string `json:"state"`
	URL     string `json:"url"`
	HTMLURL string `json:"html_url"`
}

func handleListRepos(ctx context.Context, client *github.Client, args json.RawMessage) (interface{}, error) {
	var params struct {
		Owner   string `json:"owner"`
		Type    string `json:"type"`
		PerPage int    `json:"per_page"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if err := validateOwner(params.Owner); err != nil {
		return nil, err
	}
	if !repoListTypes[params.Type] {
		return nil, fmt.Errorf("invalid 'type': must be one of all, owner, public, private, forks, sources, member")
	}
	if params.PerPage <= 0 || params.PerPage > 100 {
		params.PerPage = 30
	}

	opt := &github.RepositoryListByUserOptions{
		Type: params.Type,
		ListOptions: github.ListOptions{
			PerPage: params.PerPage,
		},
	}

	repos, _, err := client.Repositories.ListByUser(ctx, params.Owner, opt)
	if err != nil {
		return nil, fmt.Errorf("list repos: %w", err)
	}

	results := make([]RepoResult, 0, len(repos))
	for _, r := range repos {
		lang := ""
		if r.Language != nil {
			lang = *r.Language
		}
		desc := ""
		if r.Description != nil {
			desc = *r.Description
		}
		results = append(results, RepoResult{
			Name:        r.GetName(),
			FullName:    r.GetFullName(),
			Description: desc,
			URL:         r.GetHTMLURL(),
			Private:     r.GetPrivate(),
			Fork:        r.GetFork(),
			Stars:       r.GetStargazersCount(),
			Language:    lang,
		})
	}

	return results, nil
}

func handleGetIssue(ctx context.Context, client *github.Client, args json.RawMessage) (interface{}, error) {
	var params struct {
		Owner       string `json:"owner"`
		Repo        string `json:"repo"`
		IssueNumber int    `json:"issue_number"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Owner == "" || params.Repo == "" || params.IssueNumber <= 0 {
		return nil, fmt.Errorf("'owner', 'repo', and 'issue_number' are required")
	}
	if err := validateOwnerRepo(params.Owner, params.Repo); err != nil {
		return nil, err
	}

	issue, _, err := client.Issues.Get(ctx, params.Owner, params.Repo, params.IssueNumber)
	if err != nil {
		return nil, fmt.Errorf("get issue: %w", err)
	}

	user := ""
	if issue.User != nil {
		user = issue.User.GetLogin()
	}

	return IssueResult{
		Number:    issue.GetNumber(),
		Title:     issue.GetTitle(),
		State:     issue.GetState(),
		Body:      issue.GetBody(),
		User:      user,
		CreatedAt: issue.GetCreatedAt().Format(time.RFC3339),
		UpdatedAt: issue.GetUpdatedAt().Format(time.RFC3339),
		URL:       issue.GetHTMLURL(),
	}, nil
}

func handleCreatePR(ctx context.Context, client *github.Client, args json.RawMessage) (interface{}, error) {
	var params PRArgs
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Owner == "" || params.Repo == "" || params.Title == "" || params.Head == "" || params.Base == "" {
		return nil, fmt.Errorf("'owner', 'repo', 'title', 'head', and 'base' are required")
	}
	if err := validateOwnerRepo(params.Owner, params.Repo); err != nil {
		return nil, err
	}

	body := params.Body
	pr := &github.NewPullRequest{
		Title: &params.Title,
		Head:  &params.Head,
		Base:  &params.Base,
		Body:  &body,
	}

	created, _, err := client.PullRequests.Create(ctx, params.Owner, params.Repo, pr)
	if err != nil {
		return nil, fmt.Errorf("create PR: %w", err)
	}

	return PRResult{
		Number:  created.GetNumber(),
		Title:   created.GetTitle(),
		State:   created.GetState(),
		URL:     created.GetURL(),
		HTMLURL: created.GetHTMLURL(),
	}, nil
}

func GetReadOnlyNotice() string {
	return "GITHUB_TOKEN not set. Running in read-only public mode. Only public repository data is accessible. Set GITHUB_TOKEN environment variable for full access (including create_pr tool)."
}
