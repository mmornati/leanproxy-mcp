package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthstore"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthutil"
	"github.com/mmornati/leanproxy-mcp/pkg/proxy"
	"github.com/mmornati/leanproxy-mcp/pkg/telemetry"
)

type HTTPClientServer struct {
	name           string
	config         *migrate.ServerConfig
	mcpClient      *client.Client
	state          ServerState
	mu             sync.RWMutex
	reconnectGate  chan struct{}
	pendingCleanup *httpClientCleanup
	activityMu     sync.Mutex
	activeOps      int
	draining       bool
	activityCh     chan struct{}
	logger         *slog.Logger
	// initResult is the InitializeResult of the current connection, from
	// mcp-go's own Initialize (the handshake is never sent as a tool call).
	initResult atomic.Pointer[InitializeResult]
	// generation counts successful (re)connections.
	generation atomic.Uint64
	// events receives this server's lifecycle events (set by the pool).
	events *eventHub
	// messages receives the requests and notifications the server
	// initiates (set by the pool; issue #308).
	messages *messageHub
	// inbound tracks the server-to-client requests of the current
	// connection.
	inbound     atomic.Pointer[inboundRequests]
	oauthStore  *oauthstore.Store
	oauthTokens *managedOAuthTokens
	// authHeader is the Authorization value of `auth.type: bearer`. It is
	// merged into the configured headers: mcp-go's WithHTTPHeaders replaces
	// the whole map, so a second option would drop every custom header.
	authHeader string
	// conn records connection outcomes for Snapshot.
	conn connStatus
	// listenFailures thins out the log of a listening stream that keeps
	// failing to open (see transportLogger).
	listenFailures listenFailures
}

type httpClientCleanup struct {
	done chan struct{}
	err  error
}

func NewHTTPClientServer(name string, config *migrate.ServerConfig, logger *slog.Logger) *HTTPClientServer {
	// Whatever this server logs is scrubbed of URL secrets and bounded.
	logger = upstreamLogger(logger)

	var authHeader string
	if config.HTTP != nil && config.HTTP.Auth != nil {
		authCfg := config.HTTP.Auth
		authType := strings.ToLower(strings.TrimSpace(authCfg.Type))

		switch authType {
		case "bearer":
			if authCfg.ClientSecret == "" {
				logger.Warn("http_pool: bearer auth configured but client_secret is empty", "server", name)
				break
			}
			authHeader = "Bearer " + authCfg.ClientSecret
		case "oauth2":
			// The persistent store can fail to open; buildClient constructs
			// OAuth options there so the connection reports that failure.
		default:
			if authType != "" {
				logger.Warn("http_pool: unknown auth type, skipping authentication", "server", name, "auth_type", authCfg.Type)
			}
		}
	}

	return &HTTPClientServer{
		name:          name,
		config:        config,
		state:         StateStarting,
		logger:        logger,
		authHeader:    authHeader,
		activityCh:    make(chan struct{}),
		reconnectGate: make(chan struct{}, 1),
	}
}

func (s *HTTPClientServer) lockReconnect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.reconnectGate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s.reconnectGate
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *HTTPClientServer) unlockReconnect() {
	<-s.reconnectGate
}

func (s *HTTPClientServer) waitPendingCleanup(ctx context.Context) error {
	cleanup := s.pendingCleanup
	if cleanup == nil {
		return nil
	}
	select {
	case <-cleanup.done:
		// The cleanup is over either way. Keeping a failed one would refuse
		// every later connection for an error that cannot be retried.
		s.pendingCleanup = nil
		if cleanup.err != nil {
			s.logger.Warn("http_pool: closing the previous client failed", "server", s.name, "error", cleanup.err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *HTTPClientServer) cleanupFailedClient(c *client.Client, db *oauthstore.Store, tokens *managedOAuthTokens, inbound *inboundRequests) {
	if tokens != nil {
		tokens.Stop()
	}
	cleanup := &httpClientCleanup{done: make(chan struct{})}
	s.pendingCleanup = cleanup
	go func() {
		_ = c.Close()
		inbound.cancelAll()
		if tokens != nil {
			cleanup.err = tokens.Close(context.Background())
		}
		if cleanup.err == nil && db != nil {
			cleanup.err = db.Close()
		}
		close(cleanup.done)
	}()
}

func (s *HTTPClientServer) signalActivityLocked() {
	close(s.activityCh)
	s.activityCh = make(chan struct{})
}

func (s *HTTPClientServer) beginActivity() (func(), error) {
	s.activityMu.Lock()
	if s.draining {
		s.activityMu.Unlock()
		return nil, fmt.Errorf("http_pool: server %s is closing or reconnecting", s.name)
	}
	s.activeOps++
	s.signalActivityLocked()
	s.activityMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.activityMu.Lock()
			s.activeOps--
			s.signalActivityLocked()
			s.activityMu.Unlock()
		})
	}, nil
}

func (s *HTTPClientServer) beginDrain(ctx context.Context) error {
	s.activityMu.Lock()
	s.draining = true
	s.signalActivityLocked()
	s.activityMu.Unlock()
	s.mu.RLock()
	c, tokens := s.mcpClient, s.oauthTokens
	s.mu.RUnlock()
	if tokens != nil {
		tokens.Stop()
	}
	if c != nil {
		_ = c.Close()
	}
	s.activityMu.Lock()
	for s.activeOps > 0 {
		changed := s.activityCh
		s.activityMu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
		s.activityMu.Lock()
	}
	s.activityMu.Unlock()
	return nil
}

func (s *HTTPClientServer) endDrain() {
	s.activityMu.Lock()
	s.draining = false
	s.signalActivityLocked()
	s.activityMu.Unlock()
}

func withHTTPClient[T any](s *HTTPClientServer, ctx context.Context, call func(*client.Client) (T, error)) (T, error) {
	var zero T
	for attempt := 0; attempt < 2; attempt++ {
		c, err := s.ensureConnected(ctx)
		if err != nil {
			return zero, err
		}
		release, err := s.beginActivity()
		if err != nil {
			return zero, err
		}
		s.mu.RLock()
		current, state := s.mcpClient, s.state
		s.mu.RUnlock()
		if current != c || state == StateStopped {
			release()
			if state == StateStopped {
				return zero, fmt.Errorf("http_pool: server %s is closed", s.name)
			}
			continue
		}
		result, callErr := call(c)
		release()
		if callErr == nil || attempt == 1 || ctx.Err() != nil || !isTransportError(callErr) {
			return result, s.withLoginHint(callErr)
		}
		s.logger.Warn("http_pool: request failed, reconnecting", "server", s.name, "error", callErr)
		// Another request may already have replaced the failed client: only
		// the client this call used is marked for reconnection.
		s.mu.Lock()
		if s.mcpClient == c && s.state != StateStopped {
			s.state = StateDisconnected
		}
		s.mu.Unlock()
	}
	return zero, errors.New("http_pool: request retry exhausted")
}

// withLoginHint names the command that fixes an upstream asking for a new
// OAuth authorization: no token saved yet, or one that can no longer be
// refreshed.
func (s *HTTPClientServer) withLoginHint(err error) error {
	if err == nil || !errors.Is(err, transport.ErrOAuthAuthorizationRequired) {
		return err
	}
	return fmt.Errorf("%w; run `leanproxy-mcp server login %s`", err, s.name)
}

func (s *HTTPClientServer) getState() ServerState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

func (s *HTTPClientServer) setState(state ServerState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = state
}

func (s *HTTPClientServer) buildClient(ctx context.Context) (*client.Client, *oauthstore.Store, *managedOAuthTokens, error) {
	baseURL := s.config.HTTP.URL
	s.logger.Debug("http_pool: creating StreamableHTTP client", "server", s.name, "url", logURL(baseURL))

	headers := make(map[string]string)
	if s.config.HTTP != nil && s.config.HTTP.Headers != nil {
		for k, v := range s.config.HTTP.Headers {
			headers[k] = v
		}
	}
	if s.authHeader != "" {
		headers["Authorization"] = s.authHeader
	}

	// A basic http.Client whose Transport injects the W3C `traceparent`
	// header from the calling request's context (issue #317). This is
	// always installed, telemetry enabled or not: with telemetry disabled
	// the global propagator is the SDK's default no-op, so injection is a
	// cheap no-op (see telemetry.WrapTransport).
	//
	// A redirect is followed only to the origin of the configured URL:
	// net/http would otherwise re-send the configured headers, and on
	// 307/308 the request body, to whatever host the upstream names.
	httpClient := &http.Client{
		Transport:     telemetry.WrapTransport(http.DefaultTransport),
		CheckRedirect: oauthutil.SameOriginRedirectPolicy,
	}
	opts := []transport.StreamableHTTPCOption{
		transport.WithHTTPHeaders(headers),
		transport.WithHTTPBasicClient(httpClient),
		// mcp-go logs each failed attempt to open the listening stream
		// with the upstream's whole error body: bound it, and say it less
		// and less often while it keeps failing.
		transport.WithHTTPLogger(transportLogger(s.logger, s.name, &s.listenFailures)),
		// Same deprecation as WithContinuousListening below.
		transport.WithContinuousListeningBackoff(listenRetryInitial, listenRetryMax), //nolint:staticcheck // SA1019: see below
		// Open the GET stream: a server may send its server-to-client
		// requests and notifications there rather than on the response
		// stream of the call that triggered them (#308). A server without
		// one answers 405 and the client stops asking.
		//
		// Deprecated in mcp-go for protocol 2026-07-28, which replaces the
		// GET stream with subscriptions/listen. The proxy speaks the
		// revisions up to 2025-11-25 to its upstreams, where the GET
		// stream is the only way to receive those messages; moving to
		// Client.Listen goes with supporting the newer revision.
		transport.WithContinuousListening(), //nolint:staticcheck // SA1019: see above
	}

	var oauthDB *oauthstore.Store
	var oauthTokens *managedOAuthTokens
	if s.config.HTTP.Auth != nil && strings.EqualFold(strings.TrimSpace(s.config.HTTP.Auth.Type), "oauth2") {
		authCfg := s.config.HTTP.Auth
		storePath, err := oauthstore.ResolvePath(authCfg.TokenStorePath)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("http_pool: resolve OAuth token store: %w", err)
		}
		oauthDB, err = oauthstore.Open(storePath)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("http_pool: open OAuth token store: %w", err)
		}
		fail := func(err error) (*client.Client, *oauthstore.Store, *managedOAuthTokens, error) {
			_ = oauthDB.Close()
			return nil, nil, nil, err
		}

		// Only what the operator wrote in the config is trusted as an OAuth
		// origin, never a value saved by an earlier sign-in.
		trustedOAuthOrigins := []string{authCfg.AuthServerMetadataURL, authCfg.CredentialsIssuer}
		credentials := oauthstore.Credentials{
			ClientID:                authCfg.ClientID,
			ClientSecret:            authCfg.ClientSecret,
			Issuer:                  authCfg.CredentialsIssuer,
			TokenEndpointAuthMethod: authCfg.TokenEndpointAuthMethod,
			AuthServerMetadataURL:   authCfg.AuthServerMetadataURL,
			ProtectedResourceURL:    authCfg.ProtectedResourceMetadataURL,
			RedirectURI:             authCfg.RedirectURI,
		}
		saved, found, err := oauthDB.GetCredentials(context.Background(), s.name, baseURL)
		if err != nil {
			return fail(fmt.Errorf("http_pool: load OAuth credentials: %w", err))
		}
		if found && (credentials.ClientID == "" || credentials.ClientID == saved.ClientID) {
			credentials = oauthstore.MergeCredentials(credentials, saved)
		}
		if credentials.ClientID == "" {
			return fail(fmt.Errorf("http_pool: OAuth credentials are not registered for server %q; run `leanproxy-mcp server login %s`", s.name, s.name))
		}
		if authCfg.AuthServerMetadataURL != "" {
			credentials.AuthServerMetadataURL = authCfg.AuthServerMetadataURL
		}
		if authCfg.ProtectedResourceMetadataURL != "" {
			credentials.ProtectedResourceURL = authCfg.ProtectedResourceMetadataURL
		}
		if authCfg.RedirectURI != "" {
			credentials.RedirectURI = authCfg.RedirectURI
		}
		protected, err := oauthutil.DiscoverProtectedResource(ctx, baseURL, credentials.ProtectedResourceURL, nil)
		if err != nil {
			var unavailable *oauthutil.MetadataUnavailable
			if !found || credentials.ClientID != saved.ClientID ||
				credentials.Issuer != saved.Issuer || credentials.Resource != saved.Resource ||
				credentials.ProtectedResourceURL == "" || credentials.ProtectedResourceURL != saved.ProtectedResourceURL || credentials.Resource == "" ||
				!errors.As(err, &unavailable) ||
				oauthutil.ValidateSecureURL(credentials.Issuer) != nil ||
				oauthutil.ValidateResourceAudience(baseURL, credentials.Resource) != nil {
				return fail(fmt.Errorf("http_pool: discover protected-resource metadata: %w", err))
			}
			valid, tokenErr := oauthDB.Tokens(s.name, baseURL, credentials.ClientID).ValidToken(ctx, credentials.Issuer)
			if tokenErr != nil {
				return fail(fmt.Errorf("http_pool: inspect saved OAuth token: %w", tokenErr))
			}
			if !valid {
				return fail(fmt.Errorf("http_pool: discover protected-resource metadata: %w; no valid saved OAuth token is available", err))
			}
			s.logger.Warn("http_pool: protected-resource metadata unavailable; using saved audience and valid token", "server", s.name)
			protected = oauthutil.ProtectedResource{Resource: credentials.Resource}
		}
		if protected.AuthorizationServer != "" && credentials.Issuer != "" &&
			protected.AuthorizationServer != credentials.Issuer {
			return fail(fmt.Errorf("http_pool: protected-resource authorization server %q differs from the saved issuer %q", protected.AuthorizationServer, credentials.Issuer))
		}
		if credentials.Resource != "" && credentials.Resource != protected.Resource && protected.MetadataURL != "" {
			return fail(fmt.Errorf("http_pool: discovered OAuth resource %q differs from the saved audience %q", protected.Resource, credentials.Resource))
		}
		if credentials.Resource == "" {
			credentials.Resource = protected.Resource
		}
		if protected.MetadataURL != "" {
			credentials.ProtectedResourceURL = protected.MetadataURL
		}
		if err := oauthutil.ValidateResourceAudience(baseURL, credentials.Resource); err != nil {
			return fail(fmt.Errorf("http_pool: invalid stored OAuth resource: %w", err))
		}
		if credentials.AuthServerMetadataURL != "" {
			// A saved (discovered) metadata URL must suit where the resource
			// lives; one the operator configured is trusted as written. A
			// saved URL that no longer passes needs a new sign-in.
			policy := oauthutil.EndpointPolicy{ResourceURL: baseURL, TrustedOrigins: trustedOAuthOrigins}
			if err := policy.Validate(credentials.AuthServerMetadataURL); err != nil {
				return fail(fmt.Errorf("http_pool: the OAuth metadata URL saved for server %q is refused: %w; if it is right, set http.auth.auth_server_metadata_url, then run `leanproxy-mcp server login %s`", s.name, err, s.name))
			}
		}
		if credentials.ProtectedResourceURL != "" {
			if err := oauthutil.ValidateSecureURL(credentials.ProtectedResourceURL); err != nil {
				return fail(fmt.Errorf("http_pool: insecure protected-resource metadata URL: %w", err))
			}
		}
		persistentTokens := oauthDB.Tokens(s.name, baseURL, credentials.ClientID)
		oauthCfg := transport.OAuthConfig{
			ClientID:                     credentials.ClientID,
			ClientSecret:                 credentials.ClientSecret,
			CredentialsIssuer:            credentials.Issuer,
			TokenEndpointAuthMethod:      credentials.TokenEndpointAuthMethod,
			RedirectURI:                  credentials.RedirectURI,
			Scopes:                       authCfg.Scopes,
			AuthServerMetadataURL:        credentials.AuthServerMetadataURL,
			ProtectedResourceMetadataURL: credentials.ProtectedResourceURL,
			PKCEEnabled:                  true,
			HTTPClient:                   oauthutil.NewOAuthHTTPClientForMetadata(credentials.Resource, credentials.AuthServerMetadataURL, trustedOAuthOrigins...),
		}
		oauthTokens = newManagedOAuthTokens(persistentTokens, oauthCfg, baseURL, credentials.Resource)
		oauthTokens.trustedOrigins = trustedOAuthOrigins
		oauthCfg.TokenStore = oauthTokens
		opts = append(opts, transport.WithHTTPOAuth(oauthCfg))
	}

	c, err := client.NewStreamableHttpClient(baseURL, opts...)
	if err != nil {
		if oauthDB != nil {
			_ = oauthDB.Close()
		}
		return nil, nil, nil, fmt.Errorf("http_pool: create client: %w", err)
	}
	if oauthTokens == nil {
		return c, oauthDB, nil, nil
	}
	return c, oauthDB, oauthTokens, nil
}

func (s *HTTPClientServer) closeClient(ctx context.Context) error {
	s.mu.Lock()
	c := s.mcpClient
	oauthDB := s.oauthStore
	oauthTokens := s.oauthTokens
	s.mcpClient = nil
	s.mu.Unlock()
	if c != nil {
		c.Close()
	}
	if oauthTokens != nil {
		err := oauthTokens.Close(ctx)
		if err != nil {
			return fmt.Errorf("http_pool: wait for OAuth refresh before closing %s: %w", s.name, err)
		}
	}
	if oauthDB != nil {
		if err := oauthDB.Close(); err != nil {
			return fmt.Errorf("http_pool: close OAuth token store for %s: %w", s.name, err)
		}
	}
	s.mu.Lock()
	s.oauthStore = nil
	s.oauthTokens = nil
	s.mu.Unlock()
	if in := s.inbound.Swap(nil); in != nil {
		in.cancelAll()
	}
	return nil
}

func (s *HTTPClientServer) connect(ctx context.Context) (*client.Client, error) {
	if err := s.lockReconnect(ctx); err != nil {
		return nil, fmt.Errorf("http_pool: wait to connect %s: %w", s.name, err)
	}
	defer s.unlockReconnect()

	s.mu.RLock()
	current := s.mcpClient
	state := s.state
	s.mu.RUnlock()

	if state == StateStopped {
		// A deliberately closed server must never be resurrected by an
		// in-flight request racing shutdown.
		return nil, fmt.Errorf("http_pool: server %s is closed", s.name)
	}

	if err := s.waitPendingCleanup(ctx); err != nil {
		return nil, fmt.Errorf("http_pool: wait for previous OAuth cleanup: %w", err)
	}
	if current != nil && state != StateDisconnected && state != StateError {
		return current, nil
	}

	// Registered before the drain: one that the caller abandons must not
	// leave the server refusing every request as "closing or reconnecting".
	defer func() {
		if s.getState() != StateStopped {
			s.endDrain()
		}
	}()
	if err := s.beginDrain(ctx); err != nil {
		return nil, fmt.Errorf("http_pool: drain before reconnecting %s: %w", s.name, err)
	}
	if err := s.closeClient(ctx); err != nil {
		s.setState(StateError)
		return nil, err
	}

	c, oauthDB, oauthTokens, err := s.buildClient(ctx)
	if err != nil {
		s.setState(StateError)
		return nil, err
	}
	inbound := &inboundRequests{}
	c.OnNotification(remoteNotificationHandler(s.name, s.events, s.generation.Load, s.messages, func() *inboundRequests { return inbound }))

	s.logger.Debug("http_pool: starting StreamableHTTP client", "server", s.name)
	// Start's context must outlive this call: the GET stream is bound to
	// it (it ends when the client is closed). It is a fresh context, not
	// the caller's: the stream serves every later call, and must not carry
	// the values (the client session) of whichever call connected first.
	if err := c.Start(context.Background()); err != nil {
		s.setState(StateError)
		s.cleanupFailedClient(c, oauthDB, oauthTokens, inbound)
		return nil, fmt.Errorf("http_pool: start: %w", err)
	}
	installRequestHandler(c, s.name, s.messages, inbound)

	s.logger.Debug("http_pool: initializing StreamableHTTP client", "server", s.name)
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	initRes, err := c.Initialize(initCtx, mcpInitializeRequest(UpstreamClientCapabilities(s.config, true)))
	if err != nil {
		s.setState(StateError)
		s.cleanupFailedClient(c, oauthDB, oauthTokens, inbound)
		return nil, fmt.Errorf("http_pool: initialize: %w", s.withLoginHint(err))
	}

	s.mu.Lock()
	s.mcpClient = c
	s.oauthStore = oauthDB
	s.oauthTokens = oauthTokens
	s.mu.Unlock()
	s.inbound.Store(inbound)
	s.listenFailures.reset()
	s.setState(StateRunning)
	gen := s.generation.Add(1)
	s.initResult.Store(fromMCPInitializeResult(initRes, gen))
	s.events.emit(ServerEvent{Server: s.name, Kind: EventSessionStarted, Generation: gen})
	s.logger.Info("http_pool: server initialized", "server", s.name)
	return c, nil
}

func (s *HTTPClientServer) Initialize(ctx context.Context) error {
	_, err := s.ensureConnected(ctx)
	return err
}

// sessionMethod answers the session-level methods the pool owns instead of
// forwarding them as a tool call: `initialize` returns the stored result of
// the connection's handshake (performed by mcp-go's Initialize) and `ping`
// is a real MCP ping. handled is false for every other method.
func (s *HTTPClientServer) sessionMethod(ctx context.Context, c *client.Client, method string) (json.RawMessage, bool, error) {
	switch method {
	case methodInitialize:
		return initializeResultJSON(s.initResult.Load()), true, nil
	case "ping":
		// Ping is deprecated for protocol 2026-07-28 (no ping RPC there);
		// on the revisions the proxy negotiates it is a real request.
		if err := c.Ping(ctx); err != nil { //nolint:staticcheck // SA1019: see above
			return nil, true, fmt.Errorf("http_pool: ping: %w", err)
		}
		return json.RawMessage(`{}`), true, nil
	default:
		return nil, false, nil
	}
}

func (s *HTTPClientServer) sessionMethodActive(ctx context.Context, method string) (json.RawMessage, bool, error) {
	if method == methodInitialize {
		if _, err := s.ensureConnected(ctx); err != nil {
			return nil, true, err
		}
		return s.sessionMethod(ctx, nil, method)
	}
	if method != "ping" {
		return nil, false, nil
	}
	type result struct {
		value   json.RawMessage
		handled bool
	}
	res, err := withHTTPClient(s, ctx, func(c *client.Client) (result, error) {
		value, handled, err := s.sessionMethod(ctx, c, method)
		return result{value: value, handled: handled}, err
	})
	return res.value, res.handled, err
}

func (s *HTTPClientServer) rawRequestActive(ctx context.Context, method string, params json.RawMessage) (*proxy.JSONRPCResponse, error) {
	return withHTTPClient(s, ctx, func(c *client.Client) (*proxy.JSONRPCResponse, error) {
		result, rpcErr, err := rawRequest(ctx, c, method, params)
		if err != nil {
			return nil, err
		}
		return &proxy.JSONRPCResponse{JSONRPC: "2.0", Result: result, Error: rpcErr}, nil
	})
}

// httpServerCloseTimeout bounds the close of one server.
const httpServerCloseTimeout = 85 * time.Second

func (s *HTTPClientServer) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), httpServerCloseTimeout)
	defer cancel()
	if err := s.lockReconnect(ctx); err != nil {
		return fmt.Errorf("http_pool: wait to close %s: %w", s.name, err)
	}
	defer s.unlockReconnect()
	if err := s.waitPendingCleanup(ctx); err != nil {
		return fmt.Errorf("http_pool: wait for previous OAuth cleanup: %w", err)
	}
	if err := s.beginDrain(ctx); err != nil {
		return err
	}
	if err := s.closeClient(ctx); err != nil {
		return err
	}
	s.setState(StateStopped)
	return nil
}

func (s *HTTPClientServer) ListTools(ctx context.Context) ([]mcp.Tool, error) {
	resp, err := withHTTPClient(s, ctx, func(c *client.Client) (*mcp.ListToolsResult, error) {
		return c.ListTools(ctx, mcp.ListToolsRequest{})
	})
	if err != nil {
		return nil, fmt.Errorf("http_pool: list tools: %w", err)
	}

	return resp.Tools, nil
}

func (s *HTTPClientServer) CallTool(ctx context.Context, name string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	call := func(c *client.Client) (*mcp.CallToolResult, error) {
		return c.CallTool(ctx, mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name:      name,
				Arguments: args,
			},
		})
	}
	result, err := withHTTPClient(s, ctx, call)
	if err != nil {
		return nil, fmt.Errorf("http_pool: call tool: %w", err)
	}

	return result, nil
}

type HTTPClientPool struct {
	servers      map[string]*HTTPClientServer
	mu           sync.RWMutex
	logger       *slog.Logger
	ctx          context.Context
	cancel       context.CancelFunc
	rateLimiters *serverRateLimiters
	events       eventHub
	messages     messageHub
}

func NewHTTPClientPool(logger *slog.Logger) *HTTPClientPool {
	if logger == nil {
		logger = slog.Default()
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &HTTPClientPool{
		servers:      make(map[string]*HTTPClientServer),
		logger:       upstreamLogger(logger),
		ctx:          ctx,
		cancel:       cancel,
		rateLimiters: newServerRateLimiters(),
	}
}

func (p *HTTPClientPool) StartServer(ctx context.Context, config *migrate.ServerConfig) error {
	if config.HTTP == nil || config.HTTP.URL == "" {
		return fmt.Errorf("http_pool: HTTP config is required")
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if _, exists := p.servers[config.Name]; exists {
		p.logger.Debug("http_pool: server already exists", "name", config.Name)
		return nil
	}

	server := NewHTTPClientServer(config.Name, config, p.logger)
	server.events = &p.events
	server.messages = &p.messages
	p.servers[config.Name] = server

	// Off by default; only enabled when the config sets rate_limit with a
	// positive requests_per_second (see pkg/pool/ratelimit.go).
	p.rateLimiters.set(config.Name, config.RateLimit)

	p.logger.Info("http_pool: server created", "name", config.Name, "url", logURL(config.HTTP.URL))
	warnCleartextCredentials(p.logger, "http_pool", config)

	go func() {
		initCtx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
		defer cancel()
		if err := server.Initialize(initCtx); err != nil {
			p.logger.Warn("http_pool: failed to initialize server", "name", config.Name, "error", err)
		}
	}()

	return nil
}

func (p *HTTPClientPool) ListServers() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()

	names := make([]string, 0, len(p.servers))
	for name := range p.servers {
		names = append(names, name)
	}
	return names
}

func (p *HTTPClientPool) GetServerState(name string) (ServerState, error) {
	p.mu.RLock()
	server, exists := p.servers[name]
	p.mu.RUnlock()

	if !exists {
		return "", fmt.Errorf("http_pool: server %s not found", name)
	}

	return server.getState(), nil
}

// GetServerTransport reports the transport this server is configured with.
// It always returns "http" for an HTTPClientPool member.
func (p *HTTPClientPool) GetServerTransport(name string) (string, error) {
	p.mu.RLock()
	_, exists := p.servers[name]
	p.mu.RUnlock()

	if !exists {
		return "", fmt.Errorf("http_pool: server %s not found", name)
	}
	return "http", nil
}

func (p *HTTPClientPool) SendRequest(ctx context.Context, serverName string, req *proxy.JSONRPCRequest, timeout time.Duration) (*proxy.JSONRPCResponse, error) {
	p.mu.RLock()
	server, exists := p.servers[serverName]
	p.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("http_pool: server %s not found", serverName)
	}

	ctx, cancel := boundedContext(ctx, timeout)
	defer cancel()
	if err := p.rateLimiters.wait(ctx, serverName, req.Method); err != nil {
		return nil, fmt.Errorf("http_pool: %w", err)
	}

	if result, handled, err := server.sessionMethodActive(ctx, req.Method); handled {
		if err != nil {
			return nil, err
		}
		return &proxy.JSONRPCResponse{JSONRPC: "2.0", Result: result, ID: req.ID}, nil
	}
	if forwardsRaw(req.Method) {
		response, err := server.rawRequestActive(ctx, req.Method, req.Params)
		if err != nil {
			return nil, err
		}
		response.ID = req.ID
		return response, nil
	}

	toolArgs := make(map[string]interface{})
	if req.Params != nil {
		_ = json.Unmarshal(req.Params, &toolArgs)
	}

	result, err := server.CallTool(ctx, req.Method, toolArgs)
	if err != nil {
		return nil, err
	}

	resultBytes, _ := json.Marshal(result)
	return &proxy.JSONRPCResponse{
		JSONRPC: "2.0",
		Result:  resultBytes,
		ID:      req.ID,
	}, nil
}

func (p *HTTPClientPool) SendRequestToServer(ctx context.Context, name string, method string, params json.RawMessage, timeout time.Duration) (*Response, error) {
	return p.SendRequestToServerWithID(ctx, name, method, params, timeout, 1)
}

func (p *HTTPClientPool) SendRequestToServerWithID(ctx context.Context, name string, method string, params json.RawMessage, timeout time.Duration, id int) (*Response, error) {
	p.mu.RLock()
	server, exists := p.servers[name]
	p.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("http_pool: server %s not found", name)
	}

	ctx, cancel := boundedContext(ctx, timeout)
	defer cancel()
	if err := p.rateLimiters.wait(ctx, name, method); err != nil {
		return nil, fmt.Errorf("http_pool: %w", err)
	}

	if result, handled, err := server.sessionMethodActive(ctx, method); handled {
		if err != nil {
			return nil, err
		}
		return &Response{Result: result, ID: id}, nil
	}

	if forwardsRaw(method) {
		response, err := server.rawRequestActive(ctx, method, params)
		if err != nil {
			return nil, err
		}
		return &Response{Result: response.Result, Error: response.Error, ID: id}, nil
	}

	toolArgs := make(map[string]interface{})
	if len(params) > 0 {
		_ = json.Unmarshal(params, &toolArgs)
	}

	result, err := server.CallTool(ctx, method, toolArgs)
	if err != nil {
		return nil, err
	}

	resultBytes, _ := json.Marshal(result)
	return &Response{
		Result: resultBytes,
		ID:     id,
	}, nil
}

// SendServerNotification sends a notification to the named server over its
// current connection (connecting first when needed).
func (p *HTTPClientPool) SendServerNotification(ctx context.Context, name string, method string, params map[string]interface{}) error {
	p.mu.RLock()
	server, exists := p.servers[name]
	p.mu.RUnlock()
	if !exists {
		return fmt.Errorf("http_pool: server %s not found", name)
	}
	_, err := withHTTPClient(server, ctx, func(c *client.Client) (struct{}, error) {
		return struct{}{}, sendRemoteNotification(ctx, c, method, params)
	})
	return err
}

// SetServerMessageHandler registers the handler that receives what every
// server initiates (server-to-client requests, progress, ...).
func (p *HTTPClientPool) SetServerMessageHandler(h ServerMessageHandler) {
	p.messages.set(h)
}

func (p *HTTPClientPool) RestartServer(ctx context.Context, name string) error {
	p.mu.RLock()
	server, exists := p.servers[name]
	p.mu.RUnlock()

	if !exists {
		return fmt.Errorf("http_pool: server %s not found", name)
	}

	server.setState(StateDisconnected)
	if err := server.Initialize(ctx); err != nil {
		p.logger.Error("http_pool: restart failed", "name", name, "error", err)
		return err
	}
	p.logger.Info("http_pool: server restarted", "name", name)
	return nil
}

// SetServerEventHandler registers the handler that receives every server's
// lifecycle events (new connection, tools/list_changed).
func (p *HTTPClientPool) SetServerEventHandler(fn ServerEventHandler) {
	p.events.set(fn)
}

// ServerInitializeResult returns the InitializeResult of the named server's
// current connection.
func (p *HTTPClientPool) ServerInitializeResult(name string) (*InitializeResult, bool) {
	p.mu.RLock()
	server, exists := p.servers[name]
	p.mu.RUnlock()
	if !exists {
		return nil, false
	}
	res := server.initResult.Load()
	return res, res != nil
}

// httpPoolCloseTimeout bounds HTTPClientPool.Close as a whole. One server
// may take up to httpServerCloseTimeout to drain its calls and finish an
// OAuth refresh; they are closed at the same time, so the pool does not
// need longer than the slowest of them.
var httpPoolCloseTimeout = httpServerCloseTimeout + 5*time.Second

// Close closes every server, all at once, and waits for them at most
// httpPoolCloseTimeout. The pool's lock is not held meanwhile: status and
// snapshot readers keep answering during a slow shutdown. A server that
// failed to close, or is still closing when the time is up, stays
// registered and is reported in the error.
func (p *HTTPClientPool) Close() error {
	p.cancel()

	p.mu.RLock()
	servers := make([]*HTTPClientServer, 0, len(p.servers))
	for _, server := range p.servers {
		servers = append(servers, server)
	}
	p.mu.RUnlock()

	type outcome struct {
		server *HTTPClientServer
		err    error
	}
	results := make(chan outcome, len(servers))
	for _, server := range servers {
		go func() { results <- outcome{server, server.Close()} }()
	}

	timeout := time.NewTimer(httpPoolCloseTimeout)
	defer timeout.Stop()
	closed := make(map[*HTTPClientServer]bool, len(servers))
	var closeErr error
wait:
	for range servers {
		select {
		case res := <-results:
			if res.err != nil {
				closeErr = errors.Join(closeErr, fmt.Errorf("http_pool: close server %s: %w", res.server.name, res.err))
				continue
			}
			closed[res.server] = true
		case <-timeout.C:
			break wait
		}
	}

	p.mu.Lock()
	for name, server := range p.servers {
		if closed[server] {
			delete(p.servers, name)
		}
	}
	p.mu.Unlock()

	var late []string
	for _, server := range servers {
		if !closed[server] {
			late = append(late, server.name)
		}
	}
	if closeErr == nil && len(late) > 0 {
		closeErr = fmt.Errorf("http_pool: %d server(s) did not close within %s: %s", len(late), httpPoolCloseTimeout, strings.Join(late, ", "))
	}
	return closeErr
}

func (p *HTTPClientPool) ServerCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.servers)
}

func (p *HTTPClientPool) HasServer(name string) bool {
	p.mu.RLock()
	_, exists := p.servers[name]
	p.mu.RUnlock()
	return exists
}

type UnifiedPool struct {
	stdioPool *StdioPool
	httpPool  *HTTPClientPool
	ssePool   *SSEPool
	logger    *slog.Logger
	// calls counts the requests sent to the remote (HTTP/SSE) servers,
	// for Snapshot; the stdio pool keeps its own counters.
	calls callRecorder
}

func NewUnifiedPool(stdio *StdioPool, http *HTTPClientPool, sse *SSEPool, logger *slog.Logger) *UnifiedPool {
	return &UnifiedPool{
		stdioPool: stdio,
		httpPool:  http,
		ssePool:   sse,
		logger:    logger,
	}
}

func (p *UnifiedPool) ListServers() []string {
	var servers []string
	servers = append(servers, p.stdioPool.ListServers()...)
	servers = append(servers, p.httpPool.ListServers()...)
	if p.ssePool != nil {
		servers = append(servers, p.ssePool.ListServers()...)
	}
	return servers
}

// owningTransport identifies which pool a server name belongs to, resolved
// once per call by membership (not by trying pools in order and falling
// through on error) so a real error from the owning pool - a timeout, a
// rate limit, an upstream tool error - is returned to the caller instead of
// being masked by "not found" errors from pools that were never asked about
// that server.
type owningTransport int

const (
	transportNone owningTransport = iota
	transportStdio
	transportHTTP
	transportSSE
)

func (p *UnifiedPool) resolveTransport(name string) owningTransport {
	if p.stdioPool.HasServer(name) {
		return transportStdio
	}
	if p.httpPool.HasServer(name) {
		return transportHTTP
	}
	if p.ssePool != nil && p.ssePool.HasServer(name) {
		return transportSSE
	}
	return transportNone
}

func (p *UnifiedPool) GetServerState(name string) (ServerState, error) {
	switch p.resolveTransport(name) {
	case transportStdio:
		state, err := p.stdioPool.GetServerState(name)
		if err != nil {
			return "", fmt.Errorf("unified_pool: %w", err)
		}
		return state, nil
	case transportHTTP:
		state, err := p.httpPool.GetServerState(name)
		if err != nil {
			return "", fmt.Errorf("unified_pool: %w", err)
		}
		return state, nil
	case transportSSE:
		state, err := p.ssePool.GetServerState(name)
		if err != nil {
			return "", fmt.Errorf("unified_pool: %w", err)
		}
		return state, nil
	default:
		return "", fmt.Errorf("server %s not found in any pool", name)
	}
}

// GetServerTransport reports which transport ("stdio", "http" or "sse")
// owns the named server.
func (p *UnifiedPool) GetServerTransport(name string) (string, error) {
	switch p.resolveTransport(name) {
	case transportStdio:
		return p.stdioPool.GetServerTransport(name)
	case transportHTTP:
		return p.httpPool.GetServerTransport(name)
	case transportSSE:
		return p.ssePool.GetServerTransport(name)
	default:
		return "", fmt.Errorf("server %s not found in any pool", name)
	}
}

func (p *UnifiedPool) SendRequestToServer(ctx context.Context, name string, method string, params json.RawMessage, timeout time.Duration) (*Response, error) {
	switch p.resolveTransport(name) {
	case transportStdio:
		resp, err := p.stdioPool.SendRequestToServer(ctx, name, method, params, timeout)
		if err != nil {
			return nil, fmt.Errorf("unified_pool: %w", err)
		}
		return resp, nil
	case transportHTTP:
		done := p.calls.begin(name)
		resp, err := p.httpPool.SendRequestToServer(ctx, name, method, params, timeout)
		done(resp, err)
		if err != nil {
			return nil, fmt.Errorf("unified_pool: %w", err)
		}
		return resp, nil
	case transportSSE:
		done := p.calls.begin(name)
		resp, err := p.ssePool.SendRequestToServer(ctx, name, method, params, timeout)
		done(resp, err)
		if err != nil {
			return nil, fmt.Errorf("unified_pool: %w", err)
		}
		return resp, nil
	default:
		return nil, fmt.Errorf("server %s not found in any pool", name)
	}
}

func (p *UnifiedPool) RestartServer(ctx context.Context, name string) error {
	switch p.resolveTransport(name) {
	case transportStdio:
		if err := p.stdioPool.RestartServer(ctx, name); err != nil {
			return fmt.Errorf("unified_pool: %w", err)
		}
		return nil
	case transportHTTP:
		if err := p.httpPool.RestartServer(ctx, name); err != nil {
			return fmt.Errorf("unified_pool: %w", err)
		}
		return nil
	case transportSSE:
		if err := p.ssePool.RestartServer(ctx, name); err != nil {
			return fmt.Errorf("unified_pool: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("server %s not found", name)
	}
}

// ServerInitializeResult returns the stored InitializeResult of the named
// server's current session, whatever its transport.
func (p *UnifiedPool) ServerInitializeResult(name string) (*InitializeResult, bool) {
	switch p.resolveTransport(name) {
	case transportStdio:
		return p.stdioPool.ServerInitializeResult(name)
	case transportHTTP:
		return p.httpPool.ServerInitializeResult(name)
	case transportSSE:
		return p.ssePool.ServerInitializeResult(name)
	default:
		return nil, false
	}
}

// SetServerMessageHandler registers h with every underlying pool.
func (p *UnifiedPool) SetServerMessageHandler(h ServerMessageHandler) {
	p.stdioPool.SetServerMessageHandler(h)
	p.httpPool.SetServerMessageHandler(h)
	if p.ssePool != nil {
		p.ssePool.SetServerMessageHandler(h)
	}
}

// SetServerEventHandler registers fn with every underlying pool.
func (p *UnifiedPool) SetServerEventHandler(fn ServerEventHandler) {
	p.stdioPool.SetServerEventHandler(fn)
	p.httpPool.SetServerEventHandler(fn)
	if p.ssePool != nil {
		p.ssePool.SetServerEventHandler(fn)
	}
}

func (p *UnifiedPool) SendRequestToServerWithID(ctx context.Context, name string, method string, params json.RawMessage, timeout time.Duration, id int) (*Response, error) {
	switch p.resolveTransport(name) {
	case transportStdio:
		resp, err := p.stdioPool.SendRequestToServerWithID(ctx, name, method, params, timeout, id)
		if err != nil {
			return nil, fmt.Errorf("unified_pool: %w", err)
		}
		return resp, nil
	case transportHTTP:
		done := p.calls.begin(name)
		resp, err := p.httpPool.SendRequestToServerWithID(ctx, name, method, params, timeout, id)
		done(resp, err)
		if err != nil {
			return nil, fmt.Errorf("unified_pool: %w", err)
		}
		return resp, nil
	case transportSSE:
		done := p.calls.begin(name)
		resp, err := p.ssePool.SendRequestToServerWithID(ctx, name, method, params, timeout, id)
		done(resp, err)
		if err != nil {
			return nil, fmt.Errorf("unified_pool: %w", err)
		}
		return resp, nil
	default:
		return nil, fmt.Errorf("server %s not found in any pool", name)
	}
}

func (p *UnifiedPool) SendServerNotification(ctx context.Context, name string, method string, params map[string]interface{}) error {
	switch p.resolveTransport(name) {
	case transportStdio:
		if err := p.stdioPool.SendServerNotification(ctx, name, method, params); err != nil {
			return fmt.Errorf("unified_pool: %w", err)
		}
		return nil
	case transportHTTP:
		if err := p.httpPool.SendServerNotification(ctx, name, method, params); err != nil {
			return fmt.Errorf("unified_pool: %w", err)
		}
		return nil
	case transportSSE:
		if err := p.ssePool.SendServerNotification(ctx, name, method, params); err != nil {
			return fmt.Errorf("unified_pool: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("server %s not found", name)
	}
}

func (p *UnifiedPool) Close() error {
	p.stdioPool.Close()
	p.httpPool.Close()
	if p.ssePool != nil {
		p.ssePool.Close()
	}
	return nil
}

func (p *UnifiedPool) SendRequest(ctx context.Context, serverName string, req *proxy.JSONRPCRequest, timeout time.Duration) (*proxy.JSONRPCResponse, error) {
	switch p.resolveTransport(serverName) {
	case transportStdio:
		resp, err := p.stdioPool.SendRequest(ctx, serverName, req, timeout)
		if err != nil {
			return nil, fmt.Errorf("unified_pool: %w", err)
		}
		return resp, nil
	case transportHTTP:
		resp, err := p.httpPool.SendRequest(ctx, serverName, req, timeout)
		if err != nil {
			return nil, fmt.Errorf("unified_pool: %w", err)
		}
		return resp, nil
	case transportSSE:
		resp, err := p.ssePool.SendRequest(ctx, serverName, req, timeout)
		if err != nil {
			return nil, fmt.Errorf("unified_pool: %w", err)
		}
		return resp, nil
	default:
		return nil, fmt.Errorf("server %s not found", serverName)
	}
}
