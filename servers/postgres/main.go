package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mmornati/leanproxy-mcp/internal/stdioserver"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
	"github.com/mmornati/leanproxy-mcp/pkg/postgresql"
)

const serverName = "leanproxy-mcp-postgres"
const serverVersion = "1.0.0"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg := getConfig()
	client, err := postgresql.NewPostgresClient(logger, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		fmt.Fprintf(os.Stderr, "Set LEANPROXY_POSTGRES_CONNECTION environment variable with your PostgreSQL connection string.\n")
		fmt.Fprintf(os.Stderr, "Example: LEANPROXY_POSTGRES_CONNECTION=postgres://user:pass@localhost:5432/mydb\n")
		os.Exit(1)
	}
	defer client.Close()

	if cfg.ReadOnly {
		fmt.Fprintln(os.Stderr, "postgres server running in read-only mode: postgresql_execute is disabled; set LEANPROXY_POSTGRES_READ_ONLY=false to enable it")
	} else {
		fmt.Fprintln(os.Stderr, "WARNING: postgres server running with LEANPROXY_POSTGRES_READ_ONLY=false: postgresql_execute can run INSERT/UPDATE/DELETE/DDL")
	}

	srv := newServer(logger, client)
	srv.Run("postgres")
}

func getConfig() postgresql.Config {
	cfg := postgresql.DefaultConfig()

	if connStr := os.Getenv("LEANPROXY_POSTGRES_CONNECTION"); connStr != "" {
		cfg.ConnectionString = connStr
	}

	if ps := os.Getenv("LEANPROXY_POSTGRES_POOL_SIZE"); ps != "" {
		if n, err := strconv.Atoi(ps); err == nil && n > 0 {
			cfg.PoolSize = n
		}
	}

	if st := os.Getenv("LEANPROXY_POSTGRES_STATEMENT_TIMEOUT"); st != "" {
		if d, err := time.ParseDuration(st); err == nil {
			cfg.StatementTimeout = d
		}
	}

	if mr := os.Getenv("LEANPROXY_POSTGRES_MAX_ROWS"); mr != "" {
		if n, err := strconv.Atoi(mr); err == nil && n > 0 {
			cfg.MaxRows = n
		}
	}

	if mb := os.Getenv("LEANPROXY_POSTGRES_MAX_RESULT_BYTES"); mb != "" {
		if n, err := strconv.ParseInt(mb, 10, 64); err == nil && n > 0 {
			cfg.MaxResultBytes = n
		}
	}

	if ro := os.Getenv("LEANPROXY_POSTGRES_READ_ONLY"); ro != "" {
		if b, err := strconv.ParseBool(ro); err == nil {
			cfg.ReadOnly = b
		}
	}

	return cfg
}

// newServer wires the postgres tools into the shared stdio JSON-RPC loop.
func newServer(logger *slog.Logger, client *postgresql.PostgresClient) *stdioserver.Server {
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

// mapToolError prefixes timeouts so a client can tell a slow query from a
// failed one.
func mapToolError(err error) *mcp.Error {
	errMsg := err.Error()
	if strings.Contains(errMsg, "context deadline exceeded") || strings.Contains(errMsg, "statement timeout") {
		return mcp.NewError(mcp.ErrCodeInternalError, fmt.Sprintf("query timed out: %s", errMsg))
	}
	return nil
}
