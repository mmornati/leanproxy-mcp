package pool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthstore"
)

func TestHTTPClientServerOAuthInitializeCancellationWaitsOnlyInCleanup(t *testing.T) {
	requested := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metadata":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": provider.URL, "authorization_endpoint": provider.URL + "/authorize",
				"token_endpoint": provider.URL + "/token", "code_challenge_methods_supported": []string{"S256"},
			})
		case "/token":
			close(requested)
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "new", "refresh_token": "rotated", "token_type": "Bearer", "expires_in": 3600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	path := filepath.Join(t.TempDir(), "oauth.db")
	db, err := oauthstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	resource := provider.URL + "/mcp"
	if err := db.SaveCredentials(context.Background(), "remote", resource, oauthstore.Credentials{
		ClientID: "client", Issuer: provider.URL, Resource: resource,
		AuthServerMetadataURL: provider.URL + "/metadata", TokenEndpointAuthMethod: "none",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Tokens("remote", resource, "client").SaveToken(context.Background(), &transport.Token{
		Issuer: provider.URL, AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	server := NewHTTPClientServer("remote", &migrate.ServerConfig{
		Name: "remote", HTTP: &migrate.HTTPConfig{URL: resource, Auth: &migrate.AuthConfig{Type: "oauth2", TokenStorePath: path}},
	}, nil)
	defer func() {
		releaseOnce.Do(func() { close(release) })
		_ = server.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	initialized := make(chan error, 1)
	go func() { initialized <- server.Initialize(ctx) }()
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("initialization did not start OAuth refresh")
	}
	cancel()
	select {
	case err := <-initialized:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("initialization error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled initialization waited for the refresh")
	}

	closed := make(chan error, 1)
	go func() { closed <- server.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned before refresh persistence: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	retryCtx, retryCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer retryCancel()
	if err := server.Initialize(retryCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("concurrent initialization error = %v", err)
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after refresh persisted")
	}
	token, err := db.Tokens("remote", resource, "client").GetToken(context.Background())
	if err != nil || token == nil || token.RefreshToken != "rotated" {
		t.Fatalf("saved token = %#v, error %v", token, err)
	}
}
