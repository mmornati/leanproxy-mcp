package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthstore"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthutil"
)

type synchronizedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestOAuthLoginRegistersAndPersistsCredentialsAndToken(t *testing.T) {
	srv, output, done := startLoginFixture(t, "")
	defer srv.Provider.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "OAuth sign-in completed") {
		t.Fatalf("login output did not confirm success: %q", output.String())
	}
	if strings.Contains(output.String(), "access-token-secret") || strings.Contains(output.String(), "registered-secret") {
		t.Fatalf("login output leaked credentials: %q", output.String())
	}

	store, err := oauthstore.Open(srv.Config.Servers[0].HTTP.Auth.TokenStorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	credentials, ok, err := store.GetCredentials(context.Background(), "wiz", srv.Config.Servers[0].HTTP.URL)
	if err != nil || !ok || credentials.ClientID != "registered-client" || credentials.Issuer != srv.Provider.URL {
		t.Fatalf("saved credentials = %#v, %v, %v", credentials, ok, err)
	}
	if credentials.Resource != srv.Provider.URL+"/mcp" || credentials.RedirectURI == "" || !credentials.DynamicClient {
		t.Fatalf("saved OAuth audience or callback = %#v", credentials)
	}
	token, err := store.Tokens("wiz", srv.Config.Servers[0].HTTP.URL, credentials.ClientID).GetToken(context.Background())
	if err != nil || token.AccessToken != "access-token-secret" || token.Issuer != srv.Provider.URL {
		t.Fatalf("saved token = %#v, %v", token, err)
	}
}

func TestOAuthLoginRejectsInvalidCallbackWithoutSavingToken(t *testing.T) {
	// A callback with a foreign state is no longer an authorization
	// response at all: see TestOAuthLoginIgnoresCallbackWithForeignState.
	for _, invalid := range []string{"issuer"} {
		t.Run(invalid, func(t *testing.T) {
			fixture, output, done := startLoginFixture(t, invalid)
			defer fixture.Provider.Close()
			err := <-done
			if err == nil || !strings.Contains(err.Error(), "OAuth callback rejected") {
				t.Fatalf("login error = %v, want callback rejection", err)
			}
			if strings.Contains(output.String(), "access-token-secret") {
				t.Fatalf("login output leaked token: %q", output.String())
			}
			store, err := oauthstore.Open(fixture.Config.Servers[0].HTTP.Auth.TokenStorePath)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			credentials, ok, err := store.GetCredentials(context.Background(), "wiz", fixture.Config.Servers[0].HTTP.URL)
			if err != nil || !ok {
				t.Fatalf("registered credentials were not retained: %#v, %v, %v", credentials, ok, err)
			}
			if _, err := store.Tokens("wiz", fixture.Config.Servers[0].HTTP.URL, credentials.ClientID).GetToken(context.Background()); err != transport.ErrNoToken {
				t.Fatalf("invalid callback token lookup error = %v, want ErrNoToken", err)
			}
		})
	}
}

// A request to the loopback callback that does not carry the state of the
// sign-in must not use up the single code exchange: the real authorization
// response that follows still completes the sign-in.
func TestOAuthLoginIgnoresCallbackWithForeignState(t *testing.T) {
	fixture, output, done := startLoginFixture(t, "foreign-state-first")
	defer fixture.Provider.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("login failed after a forged callback: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("login did not complete")
	}
	if !strings.Contains(output.String(), "OAuth sign-in completed") {
		t.Fatalf("login output did not confirm success: %q", output.String())
	}
}

func TestOAuthCallbackHandlerRequiresTheState(t *testing.T) {
	const host = "127.0.0.1:43210"
	calls := 0
	handler, result := newOAuthCallbackHandler(host, "the-real-state", func(q url.Values) error {
		calls++
		if q.Get("code") != "real-code" {
			t.Errorf("exchanged code %q", q.Get("code"))
		}
		return nil
	})
	get := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Host = host
		req.RemoteAddr = "127.0.0.1:50000"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	for _, forged := range []string{
		"/oauth/callback?code=x&state=y",
		"/oauth/callback?code=x",
		"/oauth/callback?error=access_denied&state=the-real-stat",
		"/oauth/callback?code=x&state=the-real-state-and-more",
	} {
		if rec := get(forged); rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d, want 400", forged, rec.Code)
		}
	}
	select {
	case err := <-result:
		t.Fatalf("a forged callback ended the sign-in: %v", err)
	default:
	}
	if calls != 0 {
		t.Fatalf("a forged callback reached the code exchange (%d calls)", calls)
	}
	if rec := get("/oauth/callback?code=real-code&state=the-real-state"); rec.Code != http.StatusOK {
		t.Fatalf("real callback = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if err := <-result; err != nil {
		t.Fatalf("result = %v", err)
	}
	if rec := get("/oauth/callback?code=real-code&state=the-real-state"); rec.Code != http.StatusGone {
		t.Fatalf("replayed callback = %d, want 410", rec.Code)
	}
	if calls != 1 {
		t.Fatalf("code exchanged %d times, want 1", calls)
	}
	// The other checks still come first.
	req := httptest.NewRequest(http.MethodGet, "/oauth/callback?code=real-code&state=the-real-state", nil)
	req.Host = "evil.example:43210"
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("foreign Host = %d, want 404", rec.Code)
	}
}

func TestOAuthCallbackServerIsBounded(t *testing.T) {
	srv := newOAuthCallbackServer(http.NotFoundHandler())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 || srv.MaxHeaderBytes <= 0 {
		t.Fatalf("unbounded callback server: %+v", srv)
	}
	if srv.WriteTimeout < 30*time.Second {
		t.Fatalf("WriteTimeout %s is shorter than the token exchange it has to cover", srv.WriteTimeout)
	}
}

func TestOAuthLoginRefusesLocalEndpointsFromPublicResourceMetadata(t *testing.T) {
	// What runOAuthLogin enforces through its endpoint policy, without
	// contacting anything: a public resource cannot name a local issuer.
	policy := oauthutil.EndpointPolicy{ResourceURL: "https://mcp.example.com/mcp"}
	if _, _, err := oauthutil.DiscoverAuthorizationMetadataFor(context.Background(), policy, "", "http://127.0.0.1:9090"); err == nil {
		t.Fatal("a loopback issuer was accepted for a public resource")
	}
}

func TestOAuthLoginReusesRegisteredCallbackAndResourceAudience(t *testing.T) {
	fixture, _, done := startLoginFixture(t, "")
	defer fixture.Provider.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	output := &synchronizedBuffer{}
	doneAgain := make(chan error, 1)
	go func() { doneAgain <- runOAuthLogin(context.Background(), output, fixture.Config.Servers[0]) }()

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(output.String(), "http://") && time.Now().Before(deadline) {
		select {
		case err := <-doneAgain:
			t.Fatalf("second login exited before printing authorization URL: %v; output=%q", err, output.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	text := output.String()
	start := strings.Index(text, "http://")
	if start < 0 {
		t.Fatalf("second login did not print authorization URL: %q", text)
	}
	end := strings.IndexByte(text[start:], '\n')
	if end < 0 {
		t.Fatalf("authorization URL not terminated: %q", text)
	}
	authorizationURL := text[start : start+end]
	parsed, err := url.Parse(authorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := parsed.Query().Get("resource"), fixture.Provider.URL+"/mcp"; got != want {
		t.Fatalf("authorization resource = %q, want %q", got, want)
	}
	resp, err := http.Get(authorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorization endpoint status = %d", resp.StatusCode)
	}
	if err := <-doneAgain; err != nil {
		t.Fatal(err)
	}
	if got := fixture.RegistrationCount.Load(); got != 1 {
		t.Fatalf("dynamic registration ran %d times, want one registration reused", got)
	}
}

func TestOAuthLoginExplainsOccupiedSavedDynamicCallback(t *testing.T) {
	fixture, _, done := startLoginFixture(t, "")
	defer fixture.Provider.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	store, err := oauthstore.Open(fixture.Config.Servers[0].HTTP.Auth.TokenStorePath)
	if err != nil {
		t.Fatal(err)
	}
	credentials, found, err := store.GetCredentials(context.Background(), "wiz", fixture.Config.Servers[0].HTTP.URL)
	if err != nil || !found {
		t.Fatalf("load saved credentials: found=%v err=%v", found, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	callbackURL, err := url.Parse(credentials.RedirectURI)
	if err != nil {
		t.Fatal(err)
	}
	callback, err := net.Listen("tcp", callbackURL.Host)
	if err != nil {
		t.Fatalf("occupy saved callback port: %v", err)
	}
	defer callback.Close()

	err = runOAuthLogin(context.Background(), io.Discard, fixture.Config.Servers[0])
	if err == nil || !strings.Contains(err.Error(), "already in use") || !strings.Contains(err.Error(), "stop the process") {
		t.Fatalf("occupied callback error = %v, want actionable recovery guidance", err)
	}
}

func TestOAuthLoginRejectsChangedResourceAudience(t *testing.T) {
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metadata" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource": provider.URL + "/mcp", "authorization_servers": []string{provider.URL},
			})
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+provider.URL+`/metadata"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer provider.Close()
	path := filepath.Join(t.TempDir(), "oauth.db")
	resourceURL := provider.URL + "/mcp"
	store, err := oauthstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCredentials(context.Background(), "remote", resourceURL, oauthstore.Credentials{
		ClientID: "client", Resource: provider.URL + "/", Issuer: provider.URL,
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	config := &migrate.ServerConfig{Name: "remote", HTTP: &migrate.HTTPConfig{
		URL: resourceURL, Auth: &migrate.AuthConfig{Type: "oauth2", TokenStorePath: path},
	}}
	err = runOAuthLogin(context.Background(), io.Discard, config)
	if err == nil || !strings.Contains(err.Error(), "differs from saved audience") {
		t.Fatalf("changed audience error = %v", err)
	}
}

type loginFixture struct {
	Provider          *httptest.Server
	Config            *migrate.Config
	RegistrationCount *atomic.Int32
}

func startLoginFixture(t *testing.T, invalidCallback string) (*loginFixture, *synchronizedBuffer, <-chan error) {
	t.Helper()
	var provider *httptest.Server
	var redirectURI string
	var expectedChallenge string
	var fixtureMu sync.Mutex
	var registrationCount atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": provider.URL, "authorization_endpoint": provider.URL + "/authorize",
			"token_endpoint": provider.URL + "/token", "registration_endpoint": provider.URL + "/register",
			"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
			"token_endpoint_auth_methods_supported":          []string{"none"},
			"code_challenge_methods_supported":               []string{"S256"},
			"authorization_response_iss_parameter_supported": true,
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		registrationCount.Add(1)
		var request struct {
			RedirectURIs             []string `json:"redirect_uris"`
			TokenEndpointAuthMethod  string   `json:"token_endpoint_auth_method"`
			GrantTypes               []string `json:"grant_types"`
			AuthorizationResourceURI string   `json:"resource"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode registration: %v", err)
		}
		if request.TokenEndpointAuthMethod != "none" {
			t.Errorf("DCR auth method = %q, want none", request.TokenEndpointAuthMethod)
		}
		if len(request.RedirectURIs) != 1 || !strings.HasPrefix(request.RedirectURIs[0], "http://127.0.0.1:") {
			t.Errorf("DCR redirect URI is not loopback: %#v", request.RedirectURIs)
		}
		fixtureMu.Lock()
		redirectURI = request.RedirectURIs[0]
		fixtureMu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"client_id": "registered-client", "client_secret": "registered-secret",
			"token_endpoint_auth_method": "none",
		})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if got, want := query.Get("resource"), provider.URL+"/mcp"; got != want {
			t.Errorf("authorization resource = %q, want %q", got, want)
		}
		fixtureMu.Lock()
		expectedChallenge = query.Get("code_challenge")
		challenge := expectedChallenge
		callbackURI := redirectURI
		fixtureMu.Unlock()
		if query.Get("code_challenge_method") != "S256" || challenge == "" {
			t.Errorf("authorization request has no S256 challenge: %#v", query)
		}
		if query.Get("scope") != "read:all offline_access" {
			t.Errorf("requested scopes = %q", query.Get("scope"))
		}
		callbackState := query.Get("state")
		if invalidCallback == "foreign-state-first" {
			// Someone else reaches the callback first, without the state.
			forged, _ := url.Parse(callbackURI)
			forgedQuery := forged.Query()
			forgedQuery.Set("code", "x")
			forgedQuery.Set("state", "attacker-state")
			forged.RawQuery = forgedQuery.Encode()
			resp, err := http.Get(forged.String())
			if err != nil {
				t.Errorf("send forged callback: %v", err)
			} else {
				if resp.StatusCode != http.StatusBadRequest {
					t.Errorf("forged callback status = %d, want 400", resp.StatusCode)
				}
				resp.Body.Close()
			}
		}
		issuer := provider.URL
		if invalidCallback == "issuer" {
			issuer = "https://attacker.example"
		}
		callback, _ := url.Parse(callbackURI)
		callbackQuery := callback.Query()
		callbackQuery.Set("code", "one-time-code")
		callbackQuery.Set("state", callbackState)
		callbackQuery.Set("iss", issuer)
		callback.RawQuery = callbackQuery.Encode()
		resp, err := http.Get(callback.String())
		if err != nil {
			t.Errorf("send loopback callback: %v", err)
			http.Error(w, "callback failed", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse token request: %v", err)
		}
		if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "one-time-code" {
			t.Errorf("unexpected token exchange form: %#v", r.Form)
		}
		if r.Form.Get("client_id") != "registered-client" {
			t.Errorf("token request client_id = %q", r.Form.Get("client_id"))
		}
		if got, want := r.Form.Get("resource"), provider.URL+"/mcp"; got != want {
			t.Errorf("token resource = %q, want %q", got, want)
		}
		if r.Form.Get("code_verifier") == "" {
			t.Error("authorization code exchange omitted the PKCE verifier")
		}
		challengeSum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		fixtureMu.Lock()
		wantChallenge := expectedChallenge
		fixtureMu.Unlock()
		if got := base64.RawURLEncoding.EncodeToString(challengeSum[:]); got != wantChallenge {
			t.Errorf("PKCE verifier does not match challenge: got %q want %q", got, wantChallenge)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "access-token-secret", "refresh_token": "refresh-token-secret",
			"token_type": "Bearer", "expires_in": 3600,
		})
	})
	provider = httptest.NewServer(mux)

	tokenPath := filepath.Join(t.TempDir(), "credentials", "oauth.db")
	config := &migrate.Config{Servers: []*migrate.ServerConfig{{
		Name: "wiz", Transport: "http",
		HTTP: &migrate.HTTPConfig{URL: provider.URL + "/mcp", Auth: &migrate.AuthConfig{
			Type: "oauth2", Scopes: []string{"read:all", "offline_access"},
			AuthServerMetadataURL: provider.URL + "/.well-known/oauth-authorization-server",
			TokenStorePath:        tokenPath,
		}},
	}}}
	output := &synchronizedBuffer{}
	done := make(chan error, 1)
	go func() { done <- runOAuthLogin(context.Background(), output, config.Servers[0]) }()

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(output.String(), "http://") && time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("login exited before printing authorization URL: %v; output=%q", err, output.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	text := output.String()
	if !strings.Contains(text, "http://") {
		t.Fatalf("login did not print authorization URL: %q", text)
	}
	start := strings.Index(text, "http://")
	end := strings.IndexByte(text[start:], '\n')
	if end < 0 {
		t.Fatalf("authorization URL not terminated: %q", text)
	}
	authorizationURL := text[start : start+end]
	resp, err := http.Get(authorizationURL)
	if err != nil {
		t.Fatalf("request authorization URL: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorization endpoint status = %d", resp.StatusCode)
	}
	return &loginFixture{Provider: provider, Config: config, RegistrationCount: &registrationCount}, output, done
}

func TestRemoteIsLoopback(t *testing.T) {
	for _, tt := range []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:1234", true},
		{"[::1]:1234", true},
		{"192.0.2.1:1234", false},
		{"invalid", false},
	} {
		if got := remoteIsLoopback(tt.addr); got != tt.want {
			t.Errorf("remoteIsLoopback(%q) = %v, want %v", tt.addr, got, tt.want)
		}
	}
}

func TestListenOAuthCallbackValidatesAndReusesConfiguredLoopbackURI(t *testing.T) {
	first, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := first.Addr().(*net.TCPAddr).Port
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	configured := fmt.Sprintf("http://127.0.0.1:%d/oauth/callback", port)
	listener, got, err := listenOAuthCallback(configured)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if got != configured || listener.Addr().(*net.TCPAddr).Port != port {
		t.Fatalf("callback = %q listener=%v, want %q at saved port", got, listener.Addr(), configured)
	}

	for _, invalid := range []string{
		"https://127.0.0.1:1234/oauth/callback",
		"http://192.0.2.1:1234/oauth/callback",
		"http://127.0.0.1:0/oauth/callback",
		"http://127.0.0.1:1234/other",
	} {
		if listener, _, err := listenOAuthCallback(invalid); err == nil {
			_ = listener.Close()
			t.Errorf("listenOAuthCallback(%q) succeeded, want validation error", invalid)
		}
	}
}

func TestOAuthDynamicRegistrationOmitsUnsupportedRefreshGrant(t *testing.T) {
	var registeredGrants []string
	var callbackURI string
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": provider.URL, "authorization_endpoint": provider.URL + "/authorize",
				"token_endpoint": provider.URL + "/token", "registration_endpoint": provider.URL + "/register",
				"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code"},
				"code_challenge_methods_supported": []string{"S256"},
			})
		case "/register":
			var request struct {
				RedirectURIs []string `json:"redirect_uris"`
				GrantTypes   []string `json:"grant_types"`
				Resource     string   `json:"resource"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode DCR request: %v", err)
			}
			registeredGrants = request.GrantTypes
			if len(request.RedirectURIs) == 1 {
				callbackURI = request.RedirectURIs[0]
			}
			if request.Resource != provider.URL+"/mcp" {
				t.Errorf("DCR resource = %q", request.Resource)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id": "code-only-client", "token_endpoint_auth_method": "none",
			})
		case "/authorize":
			callback, err := url.Parse(callbackURI)
			if err != nil {
				t.Errorf("parse callback URI: %v", err)
				return
			}
			query := callback.Query()
			query.Set("code", "one-time-code")
			query.Set("state", r.URL.Query().Get("state"))
			query.Set("iss", provider.URL)
			callback.RawQuery = query.Encode()
			response, err := http.Get(callback.String())
			if err != nil {
				t.Errorf("send callback: %v", err)
				http.Error(w, "callback failed", http.StatusBadGateway)
				return
			}
			_ = response.Body.Close()
			w.WriteHeader(http.StatusOK)
		case "/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "authorization_code" {
				t.Errorf("token grant_type = %q", r.Form.Get("grant_type"))
			}
			if r.Form.Get("resource") != provider.URL+"/mcp" {
				t.Errorf("token resource = %q", r.Form.Get("resource"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "code-only-access", "token_type": "Bearer", "expires_in": 3600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	server := &migrate.ServerConfig{
		Name: "test", Transport: "http",
		HTTP: &migrate.HTTPConfig{URL: provider.URL + "/mcp", Auth: &migrate.AuthConfig{
			Type: "oauth2", AuthServerMetadataURL: provider.URL + "/.well-known/oauth-authorization-server",
			TokenStorePath: filepath.Join(t.TempDir(), "oauth.db"),
		}},
	}
	output := &synchronizedBuffer{}
	done := make(chan error, 1)
	go func() { done <- runOAuthLogin(context.Background(), output, server) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(output.String(), "http://") && time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("login exited before authorization: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	outputText := output.String()
	start := strings.Index(outputText, "http://")
	if start < 0 {
		t.Fatalf("login did not print authorization URL: %q", outputText)
	}
	end := strings.IndexByte(outputText[start:], '\n')
	response, err := http.Get(outputText[start : start+end])
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(registeredGrants) != 1 || registeredGrants[0] != "authorization_code" {
		t.Fatalf("registered grants = %#v, want authorization_code only", registeredGrants)
	}
}
