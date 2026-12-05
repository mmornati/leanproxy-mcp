package pool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
)

// A caller that gives up while a reconnection waits for running requests
// must not leave the server refusing every later request.
func TestHTTPClientServerAbandonedReconnectStopsDraining(t *testing.T) {
	server := NewHTTPClientServer("remote", &migrate.ServerConfig{
		Name: "remote", HTTP: &migrate.HTTPConfig{URL: "https://resource.example/mcp"},
	}, nil)
	release, err := server.beginActivity()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := server.connect(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("connect error = %v, want the caller's deadline", err)
	}
	release()

	again, err := server.beginActivity()
	if err != nil {
		t.Fatalf("server still draining after an abandoned reconnect: %v", err)
	}
	again()
}

func TestHTTPClientServerLoginHint(t *testing.T) {
	server := NewHTTPClientServer("wiz", &migrate.ServerConfig{
		Name: "wiz", HTTP: &migrate.HTTPConfig{URL: "https://resource.example/mcp"},
	}, nil)
	required := fmt.Errorf("initialize: %w", transport.ErrOAuthAuthorizationRequired)
	hinted := server.withLoginHint(required)
	if !errors.Is(hinted, transport.ErrOAuthAuthorizationRequired) ||
		!strings.Contains(hinted.Error(), "leanproxy-mcp server login wiz") {
		t.Fatalf("hinted error = %v", hinted)
	}
	other := errors.New("connection refused")
	if got := server.withLoginHint(other); got != other {
		t.Fatalf("unrelated error changed: %v", got)
	}
	if got := server.withLoginHint(nil); got != nil {
		t.Fatalf("nil error changed: %v", got)
	}
}
