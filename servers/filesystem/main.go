package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/mmornati/leanproxy-mcp/internal/stdioserver"
	"github.com/mmornati/leanproxy-mcp/pkg/filesystemtools"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
)

const serverName = "leanproxy-mcp-filesystem"
const serverVersion = "1.0.0"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	allowedRoots := getAllowedRoots()
	opts := getOptions()
	client, err := filesystemtools.NewFilesystemClientWithOptions(logger, allowedRoots, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		fmt.Fprintf(os.Stderr, "Set LEANPROXY_FILESYSTEM_ROOTS environment variable with a comma-separated list of allowed directories.\n")
		fmt.Fprintf(os.Stderr, "Example: LEANPROXY_FILESYSTEM_ROOTS=/workspace/project,/workspace/data\n")
		os.Exit(1)
	}
	defer func() { _ = client.Close() }()

	if opts.ReadOnly {
		fmt.Fprintln(os.Stderr, "filesystem server running in read-only mode: write_file is disabled; set LEANPROXY_FILESYSTEM_READ_ONLY=false to enable it")
	} else {
		fmt.Fprintln(os.Stderr, "WARNING: filesystem server running with LEANPROXY_FILESYSTEM_READ_ONLY=false: write_file can create and overwrite files under the allowed root (never inside .git, never through symbolic links)")
	}

	srv := newServer(logger, client)
	srv.Run("filesystem")
}

// getOptions reads LEANPROXY_FILESYSTEM_READ_ONLY the way the Postgres and
// Redis servers read theirs: read-only unless explicitly set to a false
// value, and an unparsable value keeps the safe default.
func getOptions() filesystemtools.Options {
	opts := filesystemtools.DefaultOptions()
	if ro := os.Getenv("LEANPROXY_FILESYSTEM_READ_ONLY"); ro != "" {
		if b, err := strconv.ParseBool(ro); err == nil {
			opts.ReadOnly = b
		}
	}
	return opts
}

func getAllowedRoots() []string {
	env := os.Getenv("LEANPROXY_FILESYSTEM_ROOTS")
	if env == "" {
		return nil
	}

	parts := strings.Split(env, ",")
	roots := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			roots = append(roots, trimmed)
		}
	}
	return roots
}

// newServer wires the filesystem tools into the shared stdio JSON-RPC loop.
func newServer(logger *slog.Logger, client *filesystemtools.FilesystemClient) *stdioserver.Server {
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
		ToolTimeout:     stdioserver.ToolTimeoutFromEnv(logger),
		MaxRequestBytes: stdioserver.MaxRequestBytesFromEnv(logger),
	})
}
