package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/mmornati/leanproxy-mcp/internal/stdioserver"
	"github.com/mmornati/leanproxy-mcp/pkg/githubtools"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
	"github.com/mmornati/leanproxy-mcp/pkg/ratelimit"
)

const serverName = "leanproxy-mcp-github"
const serverVersion = "1.0.0"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	client := githubtools.NewGitHubClient(logger)

	if client.IsReadOnly() {
		fmt.Fprintln(os.Stderr, githubtools.GetReadOnlyNotice())
	}

	srv := newServer(logger, client)
	srv.Run("github")
}

// newServer wires the GitHub tools into the shared stdio JSON-RPC loop.
func newServer(logger *slog.Logger, client *githubtools.GitHubClient) *stdioserver.Server {
	return stdioserver.New(stdioserver.Options{
		Name:    serverName,
		Version: serverVersion,
		Logger:  logger,
		ListTools: func() []mcp.Tool {
			defs := client.GetTools()
			tools := make([]mcp.Tool, 0, len(defs))
			for _, d := range defs {
				tools = append(tools, mcp.Tool{
					Name:        d.Name,
					Description: d.Description,
					InputSchema: d.InputSchema,
				})
			}
			return tools
		},
		CallTool: func(ctx context.Context, name string, args json.RawMessage) (interface{}, error) {
			return client.CallTool(ctx, name, args)
		},
		MapError:        mapToolError,
		ToolTimeout:     stdioserver.ToolTimeoutFromEnv(logger),
		MaxRequestBytes: stdioserver.MaxRequestBytesFromEnv(logger),
	})
}

// mapToolError reports an exhausted rate limit as a server error, distinct
// from the internal error every other failure maps to.
func mapToolError(err error) *mcp.Error {
	var rateErr *ratelimit.RateLimitError
	if errors.As(err, &rateErr) {
		fmt.Fprintf(os.Stderr, "WARN: GitHub API rate limit exceeded: %v\n", err)
		return mcp.NewError(mcp.ErrCodeServerError, fmt.Sprintf("rate limit exceeded: %v", err))
	}
	return nil
}
