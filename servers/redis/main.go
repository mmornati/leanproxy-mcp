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
	"github.com/mmornati/leanproxy-mcp/pkg/redistools"
)

const serverName = "leanproxy-mcp-redis"
const serverVersion = "1.0.0"

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg := getConfig()
	client, err := redistools.NewRedisClient(logger, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		fmt.Fprintf(os.Stderr, "Set LEANPROXY_REDIS_ADDRESS environment variable with your Redis address.\n")
		fmt.Fprintf(os.Stderr, "Example: LEANPROXY_REDIS_ADDRESS=127.0.0.1:6379\n")
		os.Exit(1)
	}
	defer client.Close()

	if cfg.ReadOnly {
		fmt.Fprintln(os.Stderr, "redis server running in read-only mode: redis_set and redis_delete are disabled; set LEANPROXY_REDIS_READ_ONLY=false to enable them")
	} else {
		fmt.Fprintln(os.Stderr, "WARNING: redis server running with LEANPROXY_REDIS_READ_ONLY=false: redis_set and redis_delete can modify and remove keys")
	}

	srv := newServer(logger, client)
	srv.Run("redis")
}

func getConfig() redistools.Config {
	cfg := redistools.DefaultConfig()

	if addr := os.Getenv("LEANPROXY_REDIS_ADDRESS"); addr != "" {
		cfg.Address = addr
	}

	if pw := os.Getenv("LEANPROXY_REDIS_PASSWORD"); pw != "" {
		cfg.Password = pw
	}

	if ps := os.Getenv("LEANPROXY_REDIS_POOL_SIZE"); ps != "" {
		if n, err := parseInt(ps); err == nil && n > 0 {
			cfg.PoolSize = n
		}
	}

	if tls := os.Getenv("LEANPROXY_REDIS_TLS"); tls == "true" || tls == "1" {
		cfg.UseTLS = true
	}

	if dt := os.Getenv("LEANPROXY_REDIS_DIAL_TIMEOUT"); dt != "" {
		if d, err := time.ParseDuration(dt); err == nil && d > 0 {
			cfg.DialTimeout = d
		}
	}

	if ct := os.Getenv("LEANPROXY_REDIS_COMMAND_TIMEOUT"); ct != "" {
		if d, err := time.ParseDuration(ct); err == nil && d > 0 {
			cfg.CommandTimeout = d
		}
	}

	if mb := os.Getenv("LEANPROXY_REDIS_MAX_BULK_LEN"); mb != "" {
		if n, err := parseInt(mb); err == nil {
			cfg.MaxBulkLen = int64(n)
		}
	}

	if ma := os.Getenv("LEANPROXY_REDIS_MAX_ARRAY_LEN"); ma != "" {
		if n, err := parseInt(ma); err == nil {
			cfg.MaxArrayLen = int64(n)
		}
	}

	if mk := os.Getenv("LEANPROXY_REDIS_MAX_KEYS"); mk != "" {
		if n, err := parseInt(mk); err == nil && n > 0 {
			cfg.MaxKeys = n
		}
	}

	if ro := os.Getenv("LEANPROXY_REDIS_READ_ONLY"); ro != "" {
		if b, err := strconv.ParseBool(ro); err == nil {
			cfg.ReadOnly = b
		}
	}

	return cfg
}

func parseInt(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty string")
	}
	var n int
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not a number: %s", s)
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}

// newServer wires the redis tools into the shared stdio JSON-RPC loop.
func newServer(logger *slog.Logger, client *redistools.RedisClient) *stdioserver.Server {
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

// mapToolError prefixes connection failures so a client can tell an
// unreachable Redis from a failed command.
func mapToolError(err error) *mcp.Error {
	errMsg := err.Error()
	if strings.Contains(errMsg, "connection refused") || strings.Contains(errMsg, "i/o timeout") {
		return mcp.NewError(mcp.ErrCodeInternalError, fmt.Sprintf("redis connection error: %s", errMsg))
	}
	return nil
}
