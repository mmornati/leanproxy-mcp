package pool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthstore"
)

func TestHTTPClientServerCloseWaitsForListenerRefresh(t *testing.T) {
	requested := make(chan struct{})
	release := make(chan struct{})
	releaseRefresh := sync.OnceFunc(func() { close(release) })
	initialized := make(chan struct{})
	var db *oauthstore.Store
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
		case "/mcp":
			if r.Method == http.MethodGet {
				// The listener may connect before the client has sent its
				// initialized notification. Expiring the token then would
				// make Initialize wait for the refresh held below.
				select {
				case <-initialized:
				case <-r.Context().Done():
					return
				}
				if err := db.Tokens("remote", provider.URL+"/mcp", "client").SaveToken(context.Background(), &transport.Token{
					Issuer: provider.URL, AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Minute),
				}); err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			var request struct {
				Method string          `json:"method"`
				ID     json.RawMessage `json:"id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&request)
			if request.Method == "notifications/initialized" {
				close(initialized)
			}
			if request.Method != "initialize" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,"result":{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"upstream","version":"1"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	defer releaseRefresh() // or a failed test would hang in provider.Close
	path := filepath.Join(t.TempDir(), "oauth.db")
	var err error
	db, err = oauthstore.Open(path)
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
		Issuer: provider.URL, AccessToken: "valid", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	server := NewHTTPClientServer("remote", &migrate.ServerConfig{
		Name: "remote", HTTP: &migrate.HTTPConfig{URL: resource, Auth: &migrate.AuthConfig{Type: "oauth2", TokenStorePath: path}},
	}, nil)
	if err := server.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("continuous listener did not start OAuth refresh")
	}
	done := make(chan error, 1)
	go func() { done <- server.Close() }()
	select {
	case err := <-done:
		t.Fatalf("Close returned before listener refresh completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseRefresh()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got, err := db.Tokens("remote", resource, "client").GetToken(context.Background())
	if err != nil || got.RefreshToken != "rotated" {
		t.Fatalf("listener refresh token = %#v, error %v", got, err)
	}
}

func TestManagedOAuthRefreshPersistsBeforeClosingAndFencesNewCalls(t *testing.T) {
	requested := make(chan struct{})
	release := make(chan struct{})
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metadata":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": provider.URL, "authorization_endpoint": provider.URL + "/authorize",
				"token_endpoint": provider.URL + "/token", "code_challenge_methods_supported": []string{"S256"},
			})
		case "/token":
			w.Header().Set("Location", provider.URL+"/redirected-token")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/redirected-token":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if r.Form.Get("resource") != provider.URL+"/mcp" {
				t.Errorf("refresh resource = %q", r.Form.Get("resource"))
			}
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
	resource := provider.URL + "/mcp"
	tokens := db.Tokens("remote", resource, "client")
	if err := tokens.SaveToken(context.Background(), &transport.Token{
		Issuer: provider.URL, AccessToken: "old", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	cfg := transport.OAuthConfig{
		ClientID: "client", CredentialsIssuer: provider.URL, TokenEndpointAuthMethod: "none",
		AuthServerMetadataURL: provider.URL + "/metadata",
	}
	managed := newManagedOAuthTokens(tokens, cfg, resource, resource)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { _, err := managed.GetToken(ctx); result <- err }()
	<-requested
	managed.mu.Lock()
	flight := managed.flight
	managed.mu.Unlock()
	if flight == nil {
		t.Fatal("refresh flight finished before the provider response")
	}
	otherDB, err := oauthstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer otherDB.Close()
	otherResult := make(chan *transport.Token, 1)
	otherErr := make(chan error, 1)
	go func() {
		token, err := otherDB.Tokens("remote", resource, "client").GetToken(context.Background())
		otherResult <- token
		otherErr <- err
	}()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled caller error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled caller did not return while refresh was blocked")
	}
	closed := make(chan struct{})
	go func() { _ = managed.Close(context.Background()); close(closed) }()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer closeCancel()
	if err := managed.Close(closeCtx); err == nil {
		t.Fatal("bounded close unexpectedly returned before refresh completed")
	}
	// This exceeds the former 750ms idle-release heuristic.
	time.Sleep(time.Second)
	select {
	case <-closed:
		t.Fatal("close returned while refresh was in flight")
	default:
	}
	select {
	case err := <-otherErr:
		t.Fatalf("concurrent token reader passed an in-flight refresh: %v", err)
	default:
	}
	if _, err := managed.GetToken(context.Background()); err == nil {
		t.Fatal("new authentication was admitted after shutdown fence")
	}
	close(release)
	<-flight.done
	if flight.err != nil {
		t.Fatalf("background refresh failed: %v", flight.err)
	}
	if err := <-otherErr; err != nil {
		t.Fatal(err)
	}
	if other := <-otherResult; other.AccessToken != "new" || other.RefreshToken != "rotated" {
		t.Fatalf("concurrent token reader observed %#v", other)
	}
	<-closed
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := oauthstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.Tokens("remote", resource, "client").GetToken(context.Background())
	if err != nil || got.AccessToken != "new" || got.RefreshToken != "rotated" {
		t.Fatalf("reopened token = %#v, error %v", got, err)
	}
}

func TestManagedOAuthRefreshReleasesLeaseOnMetadataFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"issuer":"http://127.0.0.1:1","authorization_endpoint":"http://127.0.0.1:1/a","token_endpoint":"http://127.0.0.1:1/t","code_challenge_methods_supported":["S256"]}`))
	}))
	defer server.Close()
	db, err := oauthstore.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	resource := server.URL + "/mcp"
	tokens := db.Tokens("remote", resource, "client")
	if err := tokens.SaveToken(context.Background(), &transport.Token{
		Issuer: server.URL, AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	managed := newManagedOAuthTokens(tokens, transport.OAuthConfig{
		ClientID: "client", CredentialsIssuer: server.URL, AuthServerMetadataURL: server.URL + "/metadata",
	}, resource, resource)
	defer managed.Close(context.Background())
	if _, err := managed.GetToken(context.Background()); err == nil {
		t.Fatal("issuer mismatch was accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	login, err := db.LockLogin(ctx, "remote", resource)
	if err != nil {
		t.Fatalf("login remained blocked after failed refresh: %v", err)
	}
	if err := login.ReleaseLoginLock(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestManagedOAuthRefreshFailsOnMissingMetadata(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	db, err := oauthstore.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	resource := server.URL + "/mcp"
	tokens := db.Tokens("remote", resource, "client")
	if err := tokens.SaveToken(context.Background(), &transport.Token{
		Issuer: server.URL, AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	managed := newManagedOAuthTokens(tokens, transport.OAuthConfig{
		ClientID: "client", CredentialsIssuer: server.URL, AuthServerMetadataURL: server.URL + "/metadata",
	}, resource, resource)
	defer managed.Close(context.Background())
	_, err = managed.GetToken(context.Background())
	if err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Fatalf("missing metadata error = %v", err)
	}
}

func TestManagedOAuthRefreshReleasesLeaseOnTokenFailure(t *testing.T) {
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metadata" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": provider.URL, "authorization_endpoint": provider.URL + "/authorize",
				"token_endpoint": provider.URL + "/token", "code_challenge_methods_supported": []string{"S256"},
			})
			return
		}

		w.WriteHeader(http.StatusBadRequest)
	}))
	defer provider.Close()
	db, err := oauthstore.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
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
	defer managed.Close(context.Background())
	if _, err := managed.GetToken(context.Background()); err == nil {
		t.Fatal("failed token response accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	login, err := db.LockLogin(ctx, "remote", resource)
	if err != nil {
		t.Fatalf("failed refresh left login locked: %v", err)
	}
	if err := login.ReleaseLoginLock(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestManagedOAuthRejectsMismatchedTokenIssuerAndReleasesLease(t *testing.T) {
	db, err := oauthstore.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	resource := "https://resource.example/mcp"
	tokens := db.Tokens("remote", resource, "client")
	if err := tokens.SaveToken(context.Background(), &transport.Token{
		Issuer: "https://other.example", AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	managed := newManagedOAuthTokens(tokens, transport.OAuthConfig{
		ClientID: "client", CredentialsIssuer: "https://issuer.example",
	}, resource, resource)
	defer managed.Close(context.Background())
	if _, err := managed.GetToken(context.Background()); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("mismatched token issuer error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	login, err := db.LockLogin(ctx, "remote", resource)
	if err != nil {
		t.Fatalf("issuer mismatch left refresh locked: %v", err)
	}
	if err := login.ReleaseLoginLock(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestManagedOAuthPreventsSDKDetachedRefreshAtExpiryBoundary(t *testing.T) {
	db, err := oauthstore.Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	resource := "https://resource.example/mcp"
	tokens := db.Tokens("remote", resource, "client")
	expiry := time.Now().Add(time.Minute)
	if err := tokens.SaveToken(context.Background(), &transport.Token{
		Issuer: "https://issuer.example", AccessToken: "valid", RefreshToken: "refresh", ExpiresAt: expiry,
	}); err != nil {
		t.Fatal(err)
	}
	managed := newManagedOAuthTokens(tokens, transport.OAuthConfig{
		ClientID: "client", CredentialsIssuer: "https://issuer.example",
	}, resource, resource)
	defer managed.Close(context.Background())
	sdkToken, err := managed.GetToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !sdkToken.ExpiresAt.IsZero() {
		t.Fatal("SDK could start a detached refresh after this token expires")
	}
	persisted, err := tokens.GetToken(context.Background())
	if err != nil || !persisted.ExpiresAt.Equal(expiry) {
		t.Fatalf("persisted expiry changed: %v, error %v", persisted.ExpiresAt, err)
	}
}
