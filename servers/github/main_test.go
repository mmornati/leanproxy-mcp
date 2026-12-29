package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/githubtools"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
	"github.com/mmornati/leanproxy-mcp/pkg/ratelimit"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestMapToolError_RateLimit(t *testing.T) {
	rateErr := &ratelimit.RateLimitError{Remaining: 0, ResetAt: time.Now().Add(time.Minute)}

	got := mapToolError(fmt.Errorf("wrapped: %w", rateErr))
	if got == nil || got.Code != mcp.ErrCodeServerError || !strings.HasPrefix(got.Message, "rate limit exceeded: ") {
		t.Errorf("rate limit error mapped to %+v, want a server error", got)
	}
	if got := mapToolError(errors.New("anything else")); got != nil {
		t.Errorf("ordinary error mapped to %+v, want nil (default internal error)", got)
	}
}

// TestServe_WireBehaviour drives the server over the same newline-delimited
// stream a client uses, without a token and without touching the network:
// every call below is rejected before any request is built.
func TestServe_WireBehaviour(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	srv := newServer(quietLogger(), githubtools.NewGitHubClient(quietLogger()))

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"create_pr","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_issue","arguments":{"owner":"o","repo":"r/merges?","issue_number":1}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d responses, want 4: %s", len(lines), out.String())
	}
	responses := make([]mcp.Response, len(lines))
	for i, l := range lines {
		if err := json.Unmarshal([]byte(l), &responses[i]); err != nil {
			t.Fatalf("response %d: %v", i, err)
		}
	}

	var init mcp.InitializeResult
	if err := json.Unmarshal(responses[0].Result, &init); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if init.ServerInfo.Name != serverName || init.ServerInfo.Version != serverVersion {
		t.Errorf("server info = %+v", init.ServerInfo)
	}

	var list mcp.ToolsListResult
	if err := json.Unmarshal(responses[1].Result, &list); err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(list.Tools) != 2 {
		t.Errorf("read-only mode must advertise 2 tools, got %d", len(list.Tools))
	}

	if responses[2].Error == nil || !strings.Contains(responses[2].Error.Message, "read-only mode") {
		t.Errorf("create_pr without a token = %+v, want a read-only error", responses[2])
	}
	if responses[3].Error == nil || !strings.Contains(responses[3].Error.Message, "invalid 'repo'") {
		t.Errorf("hostile repo = %+v, want a validation error", responses[3])
	}
}
