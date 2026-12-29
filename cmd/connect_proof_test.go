package cmd

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/internal/gateway"
	"github.com/mmornati/leanproxy-mcp/pkg/bridge"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
	"github.com/mmornati/leanproxy-mcp/pkg/pool"
	"github.com/mmornati/leanproxy-mcp/pkg/statusfile"
	"github.com/mmornati/leanproxy-mcp/pkg/streamhttp"
)

// The real front end and the real bridge, with the status file in
// between: a gateway that proves itself is used, and one that has the
// proof off because it is set up behind a proxy is refused with what to
// do, not silently trusted.
func TestConnectAgainstTheRealFrontEnd(t *testing.T) {
	const token = "a-long-enough-test-token-0123456789"
	for _, tc := range []struct {
		name          string
		allowedHosts  []string
		wantChallenge string
		wantOut       string
	}{
		{"proves itself", nil, gateway.ChallengeOn, `"protocolVersion"`},
		{"behind a proxy", []string{"mcp.example.com"}, gateway.ChallengeOff, "--http-allowed-hosts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			store, err := statusfile.NewFileStatusStoreFromConfigDir("", slog.New(slog.DiscardHandler), filepath.Join(home, ".config", "leanproxy"))
			if err != nil {
				t.Fatal(err)
			}
			sig := make(chan os.Signal, 1)
			done := make(chan error, 1)
			opts := streamhttp.Options{Addr: "127.0.0.1:0", Token: token, AllowedHosts: tc.allowedHosts}
			quiet := slog.New(slog.DiscardHandler)
			sp := pool.NewStdioPool(1, time.Minute, quiet)
			handler := mcp.NewHandler(pool.NewUnifiedPool(sp, pool.NewHTTPClientPool(quiet), pool.NewSSEPool(quiet), quiet), quiet)
			go func() {
				done <- handleHTTP(handler, opts, nil, sig, func() { _ = sp.Close() }, store, 0)
			}()
			defer func() {
				sig <- syscall.SIGTERM
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Error("the front end did not stop")
				}
			}()

			var gateways []statusfile.StatusInfo
			deadline := time.Now().Add(5 * time.Second)
			for len(gateways) == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				gateways = gateway.Own(home)
			}
			if len(gateways) != 1 {
				t.Fatalf("the gateway's status was not found: %v", gateways)
			}
			if got := gateways[0].HTTP.Challenge; got != tc.wantChallenge {
				t.Fatalf("recorded challenge = %q, want %q", got, tc.wantChallenge)
			}

			var out bytes.Buffer
			b := bridge.New(bridge.Options{
				URL: gateways[0].HTTP.URL, Token: token, Logger: slog.New(slog.DiscardHandler),
				Unproven: gateway.Voucher(func() []statusfile.StatusInfo { return gateway.Own(home) }),
			}, &out)
			_ = b.Run(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`+"\n"))
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Fatalf("the client got: %s", out.String())
			}
		})
	}
}
