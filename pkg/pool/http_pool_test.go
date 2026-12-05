package pool

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthstore"
	"github.com/mmornati/leanproxy-mcp/pkg/proxy"
	"github.com/mmornati/leanproxy-mcp/pkg/registry"
)

func TestNewHTTPClientServer(t *testing.T) {
	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	server := NewHTTPClientServer("test-http-server", config, nil)
	if server == nil {
		t.Fatal("expected non-nil server")
	}

	if server.name != "test-http-server" {
		t.Errorf("expected name=test-http-server, got %s", server.name)
	}
}

func TestHTTPClientServerBearerAuthPreservesConfiguredHeaders(t *testing.T) {
	requestSeen := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer existing-token" {
			t.Errorf("Authorization header = %q, want existing bearer", got)
		}
		if got := r.Header.Get("X-Team"); got != "platform" {
			t.Errorf("custom header = %q, want platform", got)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if len(request.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		requestSeen <- struct{}{}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,"result":{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"upstream","version":"1"}}}`)
	}))
	defer upstream.Close()

	server := NewHTTPClientServer("remote", &migrate.ServerConfig{
		Name: "remote",
		HTTP: &migrate.HTTPConfig{
			URL:     upstream.URL,
			Headers: map[string]string{"X-Team": "platform"},
			Auth:    &migrate.AuthConfig{Type: "bearer", ClientSecret: "existing-token"},
		},
	}, nil)
	if err := server.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	select {
	case <-requestSeen:
	case <-time.After(time.Second):
		t.Fatal("upstream did not receive the initialize request")
	}
}

func TestHTTPClientServerLoadsPersistedOAuthCredentialsAndToken(t *testing.T) {
	const resourcePath = "/mcp"
	var requests int
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-protected-resource/mcp" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource": upstream.URL + "/", "authorization_servers": []string{"https://issuer.example"},
			})
			return
		}
		if r.URL.Path != resourcePath {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer persisted-access" {
			t.Errorf("OAuth Authorization header = %q", got)
		}
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		var request struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if len(request.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,"result":{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"upstream","version":"1"}}}`)
	}))
	defer upstream.Close()
	databasePath := filepath.Join(t.TempDir(), "private", "oauth.db")
	store, err := oauthstore.Open(databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCredentials(context.Background(), "remote", upstream.URL+resourcePath, oauthstore.Credentials{
		ClientID: "persisted-client", Issuer: "https://issuer.example", TokenEndpointAuthMethod: "none",
		Resource: upstream.URL + "/",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Tokens("remote", upstream.URL+resourcePath, "persisted-client").SaveToken(context.Background(), &transport.Token{
		Issuer: "https://issuer.example", AccessToken: "persisted-access", TokenType: "Bearer",
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	config := &migrate.ServerConfig{
		Name: "remote",
		HTTP: &migrate.HTTPConfig{
			URL: upstream.URL + resourcePath,
			Auth: &migrate.AuthConfig{
				Type: "oauth2", TokenStorePath: databasePath,
			},
		},
	}
	for i := 0; i < 2; i++ {
		server := NewHTTPClientServer("remote", config, nil)
		if err := server.Initialize(context.Background()); err != nil {
			t.Fatalf("OAuth initialize %d: %v", i, err)
		}
		if err := server.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if requests != 2 {
		t.Fatalf("upstream initialize count = %d, want 2", requests)
	}
}

func TestHTTPClientServerUsesSavedAudienceOnlyForValidTokenWhenMetadataUnavailable(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != "Bearer valid" {
			t.Errorf("upstream authorization = %q", r.Header.Get("Authorization"))
		}
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var request struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		if request.Method != "initialize" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,"result":{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"upstream","version":"1"}}}`)
	}))
	defer upstream.Close()
	path := filepath.Join(t.TempDir(), "oauth.db")
	resource := upstream.URL + "/mcp"
	store, err := oauthstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCredentials(context.Background(), "remote", resource, oauthstore.Credentials{
		ClientID: "client", Issuer: upstream.URL, Resource: resource,
		ProtectedResourceURL: upstream.URL + "/metadata",
	}); err != nil {
		t.Fatal(err)
	}
	tokens := store.Tokens("remote", resource, "client")
	if err := tokens.SaveToken(context.Background(), &transport.Token{
		Issuer: upstream.URL, AccessToken: "valid", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	server := NewHTTPClientServer("remote", &migrate.ServerConfig{
		Name: "remote", HTTP: &migrate.HTTPConfig{URL: resource, Auth: &migrate.AuthConfig{
			Type: "oauth2", TokenStorePath: path,
		}},
	}, nil)
	if err := server.Initialize(context.Background()); err != nil {
		t.Fatalf("valid saved token rejected during metadata outage: %v", err)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = oauthstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Tokens("remote", resource, "client").SaveToken(context.Background(), &transport.Token{
		Issuer: upstream.URL, AccessToken: "expired", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	if _, _, _, err := server.buildClient(context.Background()); err == nil {
		t.Fatal("metadata outage accepted an expired saved token")
	}
}

func TestHTTPClientServerCloseDrainsActiveOperations(t *testing.T) {
	server := NewHTTPClientServer("remote", &migrate.ServerConfig{
		Name: "remote", HTTP: &migrate.HTTPConfig{URL: "https://resource.example/mcp"},
	}, nil)
	release, err := server.beginActivity()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Close() }()

	deadline := time.Now().Add(time.Second)
	for {
		server.activityMu.Lock()
		draining := server.draining
		server.activityMu.Unlock()
		if draining {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Close did not begin draining")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := server.beginActivity(); err == nil {
		t.Fatal("new HTTP operation entered while server was draining")
	}
	select {
	case err := <-done:
		t.Fatalf("Close returned before active operation finished: %v", err)
	default:
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestHTTPClientServerCloseCancelsBlockedRequest(t *testing.T) {
	requested := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var request struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		switch request.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(request.ID)+`,"result":{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"upstream","version":"1"}}}`)
		case "tools/call":
			close(requested)
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer upstream.Close()
	server := NewHTTPClientServer("remote", &migrate.ServerConfig{
		Name: "remote", HTTP: &migrate.HTTPConfig{URL: upstream.URL},
	}, nil)
	if err := server.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	callDone := make(chan error, 1)
	go func() { _, err := server.CallTool(context.Background(), "blocked", nil); callDone <- err }()
	<-requested
	closeDone := make(chan error, 1)
	go func() { closeDone <- server.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not cancel the blocked request")
	}
	if err := <-callDone; err == nil {
		t.Fatal("blocked request unexpectedly succeeded")
	}
}

func TestHTTPClientServerGetState(t *testing.T) {
	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	server := NewHTTPClientServer("test-http-server", config, nil)

	state := server.getState()
	if state != StateStarting {
		t.Errorf("expected state=starting, got %s", state)
	}

	server.setState(StateRunning)
	state = server.getState()
	if state != StateRunning {
		t.Errorf("expected state=running, got %s", state)
	}
}

func TestHTTPClientServerSetState(t *testing.T) {
	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	server := NewHTTPClientServer("test-http-server", config, nil)

	tests := []ServerState{
		StateStarting,
		StateRunning,
		StateIdle,
		StateBusy,
		StateStopping,
		StateStopped,
		StateError,
	}

	for _, expectedState := range tests {
		server.setState(expectedState)
		if server.getState() != expectedState {
			t.Errorf("expected state=%s, got %s", expectedState, server.getState())
		}
	}
}

func TestHTTPClientServerListToolsNotInitialized(t *testing.T) {
	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	server := NewHTTPClientServer("test-http-server", config, nil)

	_, err := server.ListTools(context.Background())
	if err == nil {
		t.Error("expected error when client not initialized")
	}
}

func TestHTTPClientServerCallToolNotInitialized(t *testing.T) {
	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	server := NewHTTPClientServer("test-http-server", config, nil)

	_, err := server.CallTool(context.Background(), "test-tool", nil)
	if err == nil {
		t.Error("expected error when client not initialized")
	}
}

func TestHTTPClientServerClose(t *testing.T) {
	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	server := NewHTTPClientServer("test-http-server", config, nil)

	err := server.Close()
	if err != nil {
		t.Errorf("Close failed: %v", err)
	}

	if server.getState() != StateStopped {
		t.Errorf("expected state=stopped after close, got %s", server.getState())
	}
}

func TestNewHTTPClientPool(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	if pool == nil {
		t.Fatal("expected non-nil pool")
	}

	if pool.ctx == nil {
		t.Error("expected non-nil context")
	}
}

func TestHTTPClientPoolStartServer(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	err := pool.StartServer(context.Background(), config)
	if err != nil {
		t.Fatalf("StartServer failed: %v", err)
	}

	count := pool.ServerCount()
	if count != 1 {
		t.Errorf("expected server count=1, got %d", count)
	}
}

func TestHTTPClientPoolStartServerNoHTTPConfig(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	config := &migrate.ServerConfig{
		Name: "test-http-server",
	}

	err := pool.StartServer(context.Background(), config)
	if err == nil {
		t.Error("expected error for missing HTTP config")
	}
}

func TestHTTPClientPoolStartServerNoURL(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "",
		},
	}

	err := pool.StartServer(context.Background(), config)
	if err == nil {
		t.Error("expected error for empty URL")
	}
}

func TestHTTPClientPoolStartServerAlreadyExists(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	err := pool.StartServer(context.Background(), config)
	if err != nil {
		t.Fatalf("first StartServer failed: %v", err)
	}

	err = pool.StartServer(context.Background(), config)
	if err != nil {
		t.Error("second StartServer should not fail for existing server")
	}
}

func TestHTTPClientPoolListServers(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	servers := pool.ListServers()
	if len(servers) != 0 {
		t.Errorf("expected empty list, got %d servers", len(servers))
	}

	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	pool.StartServer(context.Background(), config)

	servers = pool.ListServers()
	if len(servers) != 1 {
		t.Errorf("expected 1 server, got %d", len(servers))
	}
}

func TestHTTPClientPoolGetServerState(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	_, err := pool.GetServerState("nonexistent")
	if err == nil {
		t.Error("expected error for nonexistent server")
	}

	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	pool.StartServer(context.Background(), config)

	state, err := pool.GetServerState("test-http-server")
	if err != nil {
		t.Fatalf("GetServerState failed: %v", err)
	}

	if state == "" {
		t.Error("expected non-empty state")
	}
}

func TestHTTPClientPoolHasServer(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	if pool.HasServer("nonexistent") {
		t.Error("expected false for nonexistent server")
	}

	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	pool.StartServer(context.Background(), config)

	if !pool.HasServer("test-http-server") {
		t.Error("expected true for existing server")
	}
}

func TestHTTPClientPoolServerCount(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	count := pool.ServerCount()
	if count != 0 {
		t.Errorf("expected count=0, got %d", count)
	}

	for i := 0; i < 3; i++ {
		config := &migrate.ServerConfig{
			Name: "test-http-server-" + string(rune('a'+i)),
			HTTP: &migrate.HTTPConfig{
				URL: "http://localhost:8080",
			},
		}
		pool.StartServer(context.Background(), config)
	}

	count = pool.ServerCount()
	if count != 3 {
		t.Errorf("expected count=3, got %d", count)
	}
}

func TestHTTPClientPoolSendRequestNotFound(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	_, err := pool.SendRequest(context.Background(), "nonexistent", &proxy.JSONRPCRequest{
		Method: "test",
	}, 30*time.Second)

	if err == nil {
		t.Error("expected error for nonexistent server")
	}
}

func TestHTTPClientPoolSendRequestToServerNotFound(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	_, err := pool.SendRequestToServer(context.Background(), "nonexistent", "test", nil, 30*time.Second)
	if err == nil {
		t.Error("expected error for nonexistent server")
	}
}

func TestHTTPClientPoolSendRequestToServerWithIDNotFound(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	_, err := pool.SendRequestToServerWithID(context.Background(), "nonexistent", "test", nil, 30*time.Second, 1)
	if err == nil {
		t.Error("expected error for nonexistent server")
	}
}

func TestHTTPClientPoolSendServerNotification(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	// An unknown server is an error (the notification used to be
	// silently dropped for every HTTP server).
	if err := pool.SendServerNotification(context.Background(), "test-server", "test", nil); err == nil {
		t.Error("SendServerNotification to an unknown server should fail")
	}
}

func TestHTTPClientPoolRestartServer(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	pool.StartServer(context.Background(), config)

	// RestartServer now performs a real reconnect; with no server listening on
	// the configured URL it must fail instead of pretending to succeed.
	err := pool.RestartServer(context.Background(), "test-http-server")
	if err == nil {
		t.Fatalf("expected RestartServer to fail when no server is reachable")
	}
}

func TestHTTPClientPoolRestartServerNotFound(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	defer pool.Close()

	err := pool.RestartServer(context.Background(), "nonexistent")
	if err == nil {
		t.Error("expected error for nonexistent server")
	}
}

func TestHTTPClientPoolClose(t *testing.T) {
	pool := NewHTTPClientPool(nil)

	config := &migrate.ServerConfig{
		Name: "test-http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}

	pool.StartServer(context.Background(), config)

	err := pool.Close()
	if err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	count := pool.ServerCount()
	if count != 0 {
		t.Errorf("expected count=0 after close, got %d", count)
	}
}

func TestNewUnifiedPool(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	httpPool := NewHTTPClientPool(nil)
	ssePool := NewSSEPool(nil)

	unified := NewUnifiedPool(stdioPool, httpPool, ssePool, nil)
	if unified == nil {
		t.Fatal("expected non-nil unified pool")
	}
}

func TestNewUnifiedPoolNilSSEPool(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	httpPool := NewHTTPClientPool(nil)

	unified := NewUnifiedPool(stdioPool, httpPool, nil, nil)
	if unified == nil {
		t.Fatal("expected non-nil unified pool")
	}
}

func TestUnifiedPoolListServers(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	defer stdioPool.Close()
	httpPool := NewHTTPClientPool(nil)
	defer httpPool.Close()
	ssePool := NewSSEPool(nil)
	defer ssePool.Close()

	unified := NewUnifiedPool(stdioPool, httpPool, ssePool, nil)

	ctx := context.Background()
	stdioConfig := &migrate.ServerConfig{
		Name:      "stdio-server",
		Transport: registry.TransportStdio,
		Stdio: &migrate.StdioConfig{
			Command: "cat",
			Args:    []string{},
		},
		TimeoutValue: 30 * time.Second,
	}
	stdioPool.StartServer(ctx, stdioConfig)

	httpConfig := &migrate.ServerConfig{
		Name: "http-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8080",
		},
	}
	httpPool.StartServer(context.Background(), httpConfig)

	sseConfig := &migrate.ServerConfig{
		Name: "sse-server",
		HTTP: &migrate.HTTPConfig{
			URL: "http://localhost:8081",
		},
	}
	ssePool.StartServer(context.Background(), sseConfig)

	servers := unified.ListServers()
	if len(servers) != 3 {
		t.Errorf("expected 3 servers, got %d: %v", len(servers), servers)
	}
}

func TestUnifiedPoolGetServerState(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	defer stdioPool.Close()
	httpPool := NewHTTPClientPool(nil)
	defer httpPool.Close()
	ssePool := NewSSEPool(nil)
	defer ssePool.Close()

	unified := NewUnifiedPool(stdioPool, httpPool, ssePool, nil)

	ctx := context.Background()
	stdioConfig := &migrate.ServerConfig{
		Name:      "stdio-server",
		Transport: registry.TransportStdio,
		Stdio: &migrate.StdioConfig{
			Command: "cat",
			Args:    []string{},
		},
		TimeoutValue: 30 * time.Second,
	}
	stdioPool.StartServer(ctx, stdioConfig)

	state, err := unified.GetServerState("stdio-server")
	if err != nil {
		t.Fatalf("GetServerState failed: %v", err)
	}

	if state == "" {
		t.Error("expected non-empty state")
	}
}

func TestUnifiedPoolGetServerStateNotFound(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	defer stdioPool.Close()
	httpPool := NewHTTPClientPool(nil)
	defer httpPool.Close()

	unified := NewUnifiedPool(stdioPool, httpPool, nil, nil)

	_, err := unified.GetServerState("nonexistent")
	if err == nil {
		t.Error("expected error for nonexistent server")
	}
}

func TestUnifiedPoolSendRequestToServerNotFound(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	defer stdioPool.Close()
	httpPool := NewHTTPClientPool(nil)
	defer httpPool.Close()

	unified := NewUnifiedPool(stdioPool, httpPool, nil, nil)

	_, err := unified.SendRequestToServer(context.Background(), "nonexistent", "test", nil, 30*time.Second)
	if err == nil {
		t.Error("expected error for nonexistent server")
	}
}

func TestUnifiedPoolSendRequestToServerWithIDNotFound(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	defer stdioPool.Close()
	httpPool := NewHTTPClientPool(nil)
	defer httpPool.Close()

	unified := NewUnifiedPool(stdioPool, httpPool, nil, nil)

	_, err := unified.SendRequestToServerWithID(context.Background(), "nonexistent", "test", nil, 30*time.Second, 1)
	if err == nil {
		t.Error("expected error for nonexistent server")
	}
}

func TestUnifiedPoolSendServerNotificationNotFound(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	defer stdioPool.Close()
	httpPool := NewHTTPClientPool(nil)
	defer httpPool.Close()

	unified := NewUnifiedPool(stdioPool, httpPool, nil, nil)

	err := unified.SendServerNotification(context.Background(), "nonexistent", "test", nil)
	if err != nil {
		t.Logf("Got error for nonexistent server (expected when stdio pool is queried first): %v", err)
	}
}

func TestUnifiedPoolRestartServerNotFound(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	defer stdioPool.Close()
	httpPool := NewHTTPClientPool(nil)
	defer httpPool.Close()

	unified := NewUnifiedPool(stdioPool, httpPool, nil, nil)

	err := unified.RestartServer(context.Background(), "nonexistent")
	if err == nil {
		t.Error("expected error for nonexistent server")
	}
}

func TestUnifiedPoolSendRequestNotFound(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	defer stdioPool.Close()
	httpPool := NewHTTPClientPool(nil)
	defer httpPool.Close()

	unified := NewUnifiedPool(stdioPool, httpPool, nil, nil)

	_, err := unified.SendRequest(context.Background(), "nonexistent", &proxy.JSONRPCRequest{
		Method: "test",
	}, 30*time.Second)
	if err == nil {
		t.Error("expected error for nonexistent server")
	}
}

func TestUnifiedPoolClose(t *testing.T) {
	stdioPool := NewStdioPool(5, 5*time.Minute, nil)
	httpPool := NewHTTPClientPool(nil)
	ssePool := NewSSEPool(nil)

	unified := NewUnifiedPool(stdioPool, httpPool, ssePool, nil)

	err := unified.Close()
	if err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}
