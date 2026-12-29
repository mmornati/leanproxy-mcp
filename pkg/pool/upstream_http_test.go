package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/stretchr/testify/require"
)

// syncBuffer is a log sink several goroutines write to.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func debugLogger(w *syncBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// --- Finding 9: what the remote pools log -------------------------------

func TestRemotePoolsNeverLogURLSecrets(t *testing.T) {
	const (
		apiKey   = "sk-query-secret-123"
		password = "userinfo-secret-456"
	)
	for _, transport := range []string{"http", "sse"} {
		t.Run(transport, func(t *testing.T) {
			// Nothing listens there: the connection fails, and the error
			// quotes the URL too.
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			addr := ln.Addr().String()
			require.NoError(t, ln.Close())

			logs := &syncBuffer{}
			config := &migrate.ServerConfig{Name: "leaky", HTTP: &migrate.HTTPConfig{
				URL: fmt.Sprintf("http://user:%s@%s/mcp?api_key=%s", password, addr, apiKey),
			}}
			var state func(string) (ServerState, error)
			if transport == "http" {
				pool := NewHTTPClientPool(debugLogger(logs))
				defer pool.Close()
				require.NoError(t, pool.StartServer(context.Background(), config))
				state = pool.GetServerState
			} else {
				pool := NewSSEPool(debugLogger(logs))
				defer pool.Close()
				require.NoError(t, pool.StartServer(context.Background(), config))
				state = pool.GetServerState
			}
			waitPoolState(t, state, "leaky", StateError)
			require.Eventually(t, func() bool {
				return strings.Contains(logs.String(), "failed to initialize server")
			}, 5*time.Second, 20*time.Millisecond)

			out := logs.String()
			require.Contains(t, out, "server created")
			require.Contains(t, out, addr+"/mcp", "the scrubbed URL is still logged")
			require.NotContains(t, out, apiKey, "the query string reached the log")
			require.NotContains(t, out, password, "the URL password reached the log")
		})
	}
}

func TestUpstreamLoggerBoundsAndScrubsValues(t *testing.T) {
	logs := &syncBuffer{}
	logger := upstreamLogger(debugLogger(logs))
	require.Same(t, logger, upstreamLogger(logger), "wrapping twice must be a no-op")

	page := "<!DOCTYPE html><html><body>" + strings.Repeat("<p>Bad gateway</p>", 500) + "END-OF-PAGE</body></html>"
	logger.Error("request failed", "err", fmt.Errorf("request failed with status 502: %s", page),
		"url", "https://host.example/mcp?api_key=SECRET1", slog.Group("g", slog.String("u", "https://u:SECRET2@host.example/")))
	logger.With("target", "https://host.example/?token=SECRET3").Info("with attrs")

	out := logs.String()
	require.Contains(t, out, "request failed with status 502")
	require.Contains(t, out, "more bytes")
	require.NotContains(t, out, "END-OF-PAGE", "the whole error page was logged")
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		require.Less(t, len(line), 2*maxLoggedValueBytes+400, "log line not bounded: %d bytes", len(line))
	}
	for _, secret := range []string{"SECRET1", "SECRET2", "SECRET3"} {
		require.NotContains(t, out, secret)
	}
}

func TestListenFailuresAreLoggedLessAndLessOften(t *testing.T) {
	logs := &syncBuffer{}
	var failures listenFailures
	logger := transportLogger(debugLogger(logs), "flaky", &failures)

	page := "<!DOCTYPE html>" + strings.Repeat("x", 4000)
	for i := 0; i < 1000; i++ {
		// What mcp-go's listenForever logs on each failed attempt.
		logger.Error(listenFailureMessage, "err", fmt.Errorf("request failed with status 503: %s", page), "retryIn", time.Second)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	require.Len(t, lines, 10, "1000 failures in a row must log 10 lines (1, 2, 4, ... 512)")
	require.Contains(t, lines[0], "server=flaky")
	require.Contains(t, lines[0], "level=WARN")
	require.Contains(t, lines[9], "consecutive_failures=512")
	require.Less(t, len(lines[9]), 1000)

	// Other messages of the transport are not thinned out.
	logger.Error("SSE stream error", "err", errors.New("boom"))
	require.Contains(t, logs.String(), "SSE stream error")

	// A new connection starts the count again.
	failures.reset()
	logger.Error(listenFailureMessage, "err", errors.New("again"))
	require.Contains(t, logs.String(), "err=again consecutive_failures=1\n")
}

// An upstream whose GET stream always fails must not be asked, nor logged,
// at a fixed interval forever.
func TestHTTPPoolBacksOffAFailingListeningStream(t *testing.T) {
	mcp := mcpserver.NewStreamableHTTPServer(newTestMCPServer())
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<!DOCTYPE html>" + strings.Repeat("<p>upstream down</p>", 300) + "END-OF-PAGE"))
			return
		}
		mcp.ServeHTTP(w, r)
	}))
	defer srv.Close()

	logs := &syncBuffer{}
	pool := NewHTTPClientPool(debugLogger(logs))
	defer pool.Close()
	require.NoError(t, pool.StartServer(context.Background(), &migrate.ServerConfig{Name: "nostream", HTTP: &migrate.HTTPConfig{URL: srv.URL}}))
	waitPoolState(t, pool.GetServerState, "nostream", StateRunning)

	require.Eventually(t, func() bool { return strings.Contains(logs.String(), listenFailureMessage) }, 5*time.Second, 20*time.Millisecond)
	out := logs.String()
	require.NotContains(t, out, "END-OF-PAGE", "the upstream's error page was copied into the log")
	require.Contains(t, out, "consecutive_failures=1")
	// With the first retry listenRetryInitial away, a second attempt
	// cannot have happened yet (the fixed interval used to be 1 s, forever).
	require.LessOrEqual(t, gets.Load(), int32(1))
}

// --- Finding 10: redirects and cleartext credentials ----------------------

func TestRemotePoolsDoNotFollowCrossOriginRedirects(t *testing.T) {
	for _, transport := range []string{"http", "sse"} {
		for _, status := range []int{http.StatusTemporaryRedirect, http.StatusFound} {
			t.Run(fmt.Sprintf("%s/%d", transport, status), func(t *testing.T) {
				var leaked atomic.Value
				var hits atomic.Int32
				other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					leaked.Store(r.Header.Get("X-API-Key") + "|" + r.Header.Get("Authorization"))
					w.WriteHeader(http.StatusTeapot)
				}))
				defer other.Close()
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, other.URL+r.URL.Path, status)
				}))
				defer upstream.Close()

				config := &migrate.ServerConfig{Name: "redir", HTTP: &migrate.HTTPConfig{
					URL:     upstream.URL + "/mcp",
					Headers: map[string]string{"X-API-Key": "header-secret"},
					Auth:    &migrate.AuthConfig{Type: "bearer", ClientSecret: "bearer-secret"},
				}}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				var err error
				if transport == "http" {
					server := NewHTTPClientServer("redir", config, nil)
					defer server.Close()
					err = server.Initialize(ctx)
				} else {
					server := NewSSEServer("redir", config, nil)
					defer server.Close()
					err = server.Initialize(ctx)
				}
				require.Error(t, err)
				require.Contains(t, err.Error(), "cross-origin redirect")
				require.Zero(t, hits.Load(), "the redirect target was contacted (it received %v)", leaked.Load())
			})
		}
	}
}

func TestRemotePoolsFollowSameOriginRedirects(t *testing.T) {
	mcp := mcpserver.NewStreamableHTTPServer(newTestMCPServer())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/mcp", http.StatusTemporaryRedirect)
			return
		}
		mcp.ServeHTTP(w, r)
	}))
	defer srv.Close()
	server := NewHTTPClientServer("moved", &migrate.ServerConfig{Name: "moved", HTTP: &migrate.HTTPConfig{URL: srv.URL + "/old"}}, nil)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, server.Initialize(ctx))
}

func TestCredentialsInCleartext(t *testing.T) {
	bearer := &migrate.AuthConfig{Type: "bearer", ClientSecret: "s3cr3t-value"}
	headers := map[string]string{"X-API-Key": "s3cr3t-value"}
	cases := []struct {
		name string
		http *migrate.HTTPConfig
		warn bool
	}{
		{"remote http with bearer", &migrate.HTTPConfig{URL: "http://mcp.example.com/mcp", Auth: bearer}, true},
		{"remote http with headers", &migrate.HTTPConfig{URL: "http://10.0.0.8:8080/mcp", Headers: headers}, true},
		{"remote http with userinfo", &migrate.HTTPConfig{URL: "http://u:s3cr3t-value@mcp.example.com/mcp"}, true},
		{"remote http without credentials", &migrate.HTTPConfig{URL: "http://mcp.example.com/mcp"}, false},
		{"remote https with bearer", &migrate.HTTPConfig{URL: "https://mcp.example.com/mcp", Auth: bearer, Headers: headers}, false},
		{"loopback http with bearer", &migrate.HTTPConfig{URL: "http://127.0.0.1:8080/mcp", Auth: bearer}, false},
		{"localhost http with headers", &migrate.HTTPConfig{URL: "http://localhost:8080/mcp", Headers: headers}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &syncBuffer{}
			config := &migrate.ServerConfig{Name: "srv", HTTP: tc.http}
			warnCleartextCredentials(upstreamLogger(debugLogger(logs)), "http_pool", config)
			out := logs.String()
			require.Equal(t, tc.warn, strings.Contains(out, "sent unencrypted"), out)
			require.NotContains(t, out, "s3cr3t-value")
		})
	}
}

func TestPoolsWarnAboutCleartextCredentialsAtStart(t *testing.T) {
	// 192.0.2.0/24 is reserved for documentation: nothing answers, and the
	// warning is logged before any connection is attempted.
	config := func() *migrate.ServerConfig {
		return &migrate.ServerConfig{Name: "plain", HTTP: &migrate.HTTPConfig{
			URL: "http://192.0.2.1:9/mcp", Headers: map[string]string{"X-API-Key": "k"},
		}}
	}
	logs := &syncBuffer{}
	httpPool := NewHTTPClientPool(debugLogger(logs))
	require.NoError(t, httpPool.StartServer(context.Background(), config()))
	require.Contains(t, logs.String(), "http_pool: credentials are configured for a plain http:// URL")
	ssePool := NewSSEPool(debugLogger(logs))
	require.NoError(t, ssePool.StartServer(context.Background(), config()))
	require.Contains(t, logs.String(), "sse_pool: credentials are configured for a plain http:// URL")
	require.NoError(t, ssePool.Close())
	require.NoError(t, httpPool.Close())
}
