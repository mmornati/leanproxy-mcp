package oauthstore

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
)

func TestStorePersistsCredentialsAndScopesTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "oauth.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got := fileMode(t, path); got != 0600 {
		t.Fatalf("database permissions = %04o, want 0600", got)
	}

	ctx := context.Background()
	credentials := Credentials{ClientID: "client-a", ClientSecret: "private-secret", Issuer: "https://issuer.example"}
	if err := store.SaveCredentials(ctx, "wiz", "https://resource.example/a", credentials); err != nil {
		t.Fatal(err)
	}
	got, ok, err := store.GetCredentials(ctx, "wiz", "https://resource.example/a")
	if err != nil || !ok || got != credentials {
		t.Fatalf("GetCredentials() = %#v, %v, %v", got, ok, err)
	}
	if _, ok, err := store.GetCredentials(ctx, "wiz", "https://resource.example/b"); err != nil || ok {
		t.Fatalf("credentials crossed resource boundary: found=%v err=%v", ok, err)
	}

	tokens := store.Tokens("wiz", "https://resource.example/a", "client-a")
	token := &transport.Token{Issuer: credentials.Issuer, AccessToken: "access-a", TokenType: "Bearer"}
	if err := tokens.SaveToken(ctx, token); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	restarted := reloaded.Tokens("wiz", "https://resource.example/a", "client-a")
	gotToken, err := restarted.GetToken(ctx)
	if err != nil || gotToken.AccessToken != "access-a" || gotToken.Issuer != credentials.Issuer {
		t.Fatalf("persisted token = %#v, %v", gotToken, err)
	}
	if _, err := reloaded.Tokens("wiz", "https://resource.example/a", "client-b").GetToken(ctx); !errors.Is(err, transport.ErrNoToken) {
		t.Fatalf("token for another client ID = %v, want ErrNoToken", err)
	}
	if _, err := reloaded.Tokens("wiz", "https://resource.example/b", "client-a").GetToken(ctx); !errors.Is(err, transport.ErrNoToken) {
		t.Fatalf("token for another resource = %v, want ErrNoToken", err)
	}
}

func TestMergeCredentialsPreservesExplicitConfiguration(t *testing.T) {
	configured := Credentials{
		AuthServerMetadataURL: "https://configured.example/metadata",
		RedirectURI:           "http://127.0.0.1:8123/oauth/callback",
	}
	saved := Credentials{
		ClientID: "saved-client", ClientSecret: "saved-secret",
		Issuer: "https://issuer.example", TokenEndpointAuthMethod: "none",
		AuthServerMetadataURL: "https://saved.example/metadata",
		ProtectedResourceURL:  "https://resource.example/prm",
		Resource:              "https://resource.example/",
		RedirectURI:           "http://127.0.0.1:9000/oauth/callback",
		DynamicClient:         true,
	}
	got := MergeCredentials(configured, saved)
	if got.ClientID != saved.ClientID || got.ClientSecret != saved.ClientSecret ||
		got.AuthServerMetadataURL != configured.AuthServerMetadataURL ||
		got.RedirectURI != configured.RedirectURI ||
		got.ProtectedResourceURL != saved.ProtectedResourceURL ||
		!got.DynamicClient {
		t.Fatalf("merged credentials = %#v", got)
	}
}

func TestTokenStoreSerializesRefreshAcrossStoreInstances(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	first := store.Tokens("server", "https://resource", "client")
	if err := first.SaveToken(ctx, &transport.Token{
		AccessToken:  "expired",
		RefreshToken: "refresh",
		ExpiresAt:    time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	expired, err := first.GetToken(ctx)
	if err != nil || expired.AccessToken != "expired" {
		t.Fatalf("first expired token read = %#v, %v", expired, err)
	}

	secondStore, err := Open(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer secondStore.Close()
	second := secondStore.Tokens("server", "https://resource", "client")
	secondResult := make(chan *transport.Token, 1)
	secondErr := make(chan error, 1)
	go func() {
		token, err := second.GetToken(ctx)
		secondResult <- token
		secondErr <- err
	}()
	time.Sleep(150 * time.Millisecond)
	replacement := &transport.Token{AccessToken: "fresh", RefreshToken: "rotated", ExpiresAt: time.Now().Add(time.Hour)}
	if err := first.SaveToken(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-secondErr:
		token := <-secondResult
		if err != nil || token.AccessToken != "fresh" {
			t.Fatalf("second store did not observe refreshed token: %#v, %v", token, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second store remained blocked after token refresh")
	}
}

func TestSaveTokenWaitsForConcurrentSQLiteWriter(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tokens := store.Tokens("server", "https://resource", "client")
	if err := tokens.SaveToken(context.Background(), &transport.Token{
		AccessToken: "old", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tokens.GetToken(context.Background()); err != nil {
		t.Fatal(err)
	}

	other, err := Open(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE oauth_refresh_lock SET expires_at = expires_at WHERE state_key = ?`, tokens.key); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	saved := make(chan error, 1)
	go func() {
		close(started)
		saved <- tokens.SaveToken(context.Background(), &transport.Token{
			AccessToken: "new", RefreshToken: "rotated", ExpiresAt: time.Now().Add(time.Hour),
		})
	}()
	<-started
	select {
	case err := <-saved:
		t.Fatalf("token save returned before the competing writer released its lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-saved:
		if err != nil {
			t.Fatalf("token save failed after competing writer released its lock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("token save remained blocked")
	}
	got, err := other.Tokens("server", "https://resource", "client").GetToken(context.Background())
	if err != nil || got.AccessToken != "new" || got.RefreshToken != "rotated" {
		t.Fatalf("persisted token = %#v, error %v", got, err)
	}
}

func TestOAuthHandlerRefreshesAndPersistsToken(t *testing.T) {
	var refreshes atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": server.URL, "authorization_endpoint": server.URL + "/authorize",
				"token_endpoint": server.URL + "/token", "response_types_supported": []string{"code"},
				"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
				"token_endpoint_auth_methods_supported": []string{"none"},
			})
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse refresh request: %v", err)
			}
			if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "old-refresh" {
				t.Errorf("unexpected refresh form: %#v", r.Form)
			}
			refreshes.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "new-access", "refresh_token": "new-refresh",
				"token_type": "Bearer", "expires_in": 3600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	store, err := Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	tokenStore := store.Tokens("server", server.URL+"/mcp", "client-id")
	if err := tokenStore.SaveToken(ctx, &transport.Token{
		Issuer: server.URL, AccessToken: "old-access", RefreshToken: "old-refresh",
		TokenType: "Bearer", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	handler := transport.NewOAuthHandler(transport.OAuthConfig{
		ClientID: "client-id", CredentialsIssuer: server.URL,
		TokenEndpointAuthMethod: "none", AuthServerMetadataURL: server.URL + "/.well-known/oauth-authorization-server",
		TokenStore: tokenStore,
	})
	handler.SetBaseURL(server.URL + "/mcp")
	header, err := handler.GetAuthorizationHeader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if header != "Bearer new-access" {
		t.Fatalf("authorization header = %q", header)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("refresh count = %d, want 1", refreshes.Load())
	}
	persisted, err := tokenStore.GetToken(ctx)
	if err != nil || persisted.RefreshToken != "new-refresh" || persisted.Issuer != server.URL {
		t.Fatalf("refreshed token = %#v, %v", persisted, err)
	}
}

func TestStoreReturnsStorageFailures(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(dir); err == nil {
		t.Fatal("Open(directory) succeeded, want a storage error")
	}
	path := filepath.Join(t.TempDir(), "oauth.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCredentials(context.Background(), "server", "resource", Credentials{ClientID: "id"}); err == nil {
		t.Fatal("SaveCredentials on closed store succeeded, want an error")
	}
}

func TestTokenStoreRejectsEmptyAccessToken(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Tokens("server", "https://resource", "client").SaveToken(
		context.Background(), &transport.Token{RefreshToken: "refresh"},
	); err == nil {
		t.Fatal("SaveToken accepted an empty access token")
	}
}

func TestLoginLocksSerializeAcrossStoreInstances(t *testing.T) {
	firstStore, err := Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer firstStore.Close()
	secondStore, err := Open(firstStore.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer secondStore.Close()

	first, err := firstStore.LockLogin(context.Background(), "server", "https://resource")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := secondStore.LockLogin(ctx, "server", "https://resource"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("concurrent login lock error = %v, want deadline", err)
	}
	if err := first.ReleaseLoginLock(context.Background()); err != nil {
		t.Fatal(err)
	}
	next, err := secondStore.LockLogin(context.Background(), "server", "https://resource")
	if err != nil {
		t.Fatalf("login could not acquire released lock: %v", err)
	}
	if err := next.ReleaseLoginLock(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestExpiredRefreshCannotOverwriteNewLeaseOwner(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "oauth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	first := store.Tokens("server", "https://resource", "client")
	if err := first.SaveToken(ctx, &transport.Token{
		AccessToken: "expired", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.GetToken(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE oauth_refresh_lock SET expires_at = 0`); err != nil {
		t.Fatal(err)
	}
	if err := first.SaveToken(ctx, &transport.Token{AccessToken: "stale", RefreshToken: "old"}); err == nil {
		t.Fatal("stale refresh overwrote token after its lease expired")
	}
	second, err := store.LockLogin(ctx, "server", "https://resource")
	if err != nil {
		t.Fatal(err)
	}
	defer second.ReleaseLoginLock(context.Background())
	if err := first.SaveToken(ctx, &transport.Token{AccessToken: "stale", RefreshToken: "old"}); err == nil {
		t.Fatal("stale refresh overwrote token after another lease owner took over")
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestResolvePath(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home directory: %v", err)
	}
	fallback, err := DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	absolute := filepath.Join(t.TempDir(), "oauth.db")
	for configured, want := range map[string]string{
		"":                   fallback,
		absolute:             absolute,
		"~/private/oauth.db": filepath.Join(home, "private", "oauth.db"),
	} {
		got, err := ResolvePath(configured)
		if err != nil || got != want {
			t.Errorf("ResolvePath(%q) = %q, %v; want %q", configured, got, err, want)
		}
	}
	// A relative path would name a different database in the gateway and in
	// `server login`, which rarely share a working directory.
	for _, relative := range []string{"oauth.db", "./oauth.db", "~other/oauth.db"} {
		if got, err := ResolvePath(relative); err == nil {
			t.Errorf("ResolvePath(%q) = %q, want an error", relative, got)
		}
	}
}

func TestOpenCreatesPrivateDatabaseFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on Windows")
	}
	path := filepath.Join(t.TempDir(), "oauth.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Fatalf("database mode = %o, want 600", mode)
	}
}
