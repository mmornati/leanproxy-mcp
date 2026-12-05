package pool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthstore"
)

func TestManagedOAuthConcurrentCallersShareRefreshAfterCancellation(t *testing.T) {
	requested := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	var exchanges atomic.Int32
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metadata":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": provider.URL, "authorization_endpoint": provider.URL + "/authorize",
				"token_endpoint": provider.URL + "/token", "code_challenge_methods_supported": []string{"S256"},
			})
		case "/token":
			if exchanges.Add(1) == 1 {
				close(requested)
			}
			<-release
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "new", "refresh_token": "rotated", "token_type": "Bearer", "expires_in": 3600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	db, err := oauthstore.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	resource := provider.URL + "/mcp"
	tokens := db.Tokens("remote", resource, "client")
	if err := tokens.SaveToken(context.Background(), &transport.Token{
		Issuer: provider.URL, AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	managed := newManagedOAuthTokens(tokens, transport.OAuthConfig{
		ClientID: "client", CredentialsIssuer: provider.URL, TokenEndpointAuthMethod: "none",
		AuthServerMetadataURL: provider.URL + "/metadata",
	}, resource, resource)
	defer func() {
		releaseOnce.Do(func() { close(release) })
		_ = managed.Close(context.Background())
		_ = db.Close()
	}()

	firstCtx, firstCancel := context.WithCancel(context.Background())
	defer firstCancel()
	firstResult := make(chan error, 1)
	go func() { _, err := managed.GetToken(firstCtx); firstResult <- err }()
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not reach provider")
	}
	secondResult := make(chan *transport.Token, 1)
	secondErr := make(chan error, 1)
	go func() {
		token, err := managed.GetToken(context.Background())
		secondResult <- token
		secondErr <- err
	}()
	firstCancel()
	select {
	case err := <-firstResult:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("first caller error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled caller did not return promptly")
	}
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer deadlineCancel()
	if _, err := managed.GetToken(deadlineCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline caller error = %v", err)
	}
	select {
	case err := <-secondErr:
		t.Fatalf("second caller returned before provider response: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-secondErr:
		token := <-secondResult
		if err != nil || token == nil || token.AccessToken != "new" || token.RefreshToken != "rotated" {
			t.Fatalf("second caller token = %#v, error %v", token, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second caller did not receive refreshed token")
	}
	if got := exchanges.Load(); got != 1 {
		t.Fatalf("provider refresh exchanges = %d, want 1", got)
	}
	persisted, err := tokens.GetToken(context.Background())
	if err != nil || persisted.RefreshToken != "rotated" {
		t.Fatalf("persisted token = %#v, error %v", persisted, err)
	}
}

func TestManagedOAuthCloseCancelsPendingLeaseWait(t *testing.T) {
	db, err := oauthstore.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	resource := "https://resource.example/mcp"
	tokens := db.Tokens("remote", resource, "client")
	if err := tokens.SaveToken(context.Background(), &transport.Token{
		Issuer: "https://issuer.example", AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	login, err := db.LockLogin(context.Background(), "remote", resource)
	if err != nil {
		t.Fatal(err)
	}
	defer login.ReleaseLoginLock(context.Background())
	managed := newManagedOAuthTokens(tokens, transport.OAuthConfig{
		ClientID: "client", CredentialsIssuer: "https://issuer.example",
	}, resource, resource)
	result := make(chan error, 1)
	go func() { _, err := managed.GetToken(context.Background()); result <- err }()
	deadline := time.Now().Add(time.Second)
	for {
		managed.mu.Lock()
		started := managed.active > 0
		managed.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("token read did not start")
		}
		time.Sleep(time.Millisecond)
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := managed.Close(closeCtx); err != nil {
		t.Fatalf("close blocked on another process's lease: %v", err)
	}
	if err := <-result; err == nil {
		t.Fatal("token read succeeded while store was closing")
	}
}
