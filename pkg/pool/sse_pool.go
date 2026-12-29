package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/oauthutil"
	"github.com/mmornati/leanproxy-mcp/pkg/proxy"
	"github.com/mmornati/leanproxy-mcp/pkg/telemetry"
)

type SSEServer struct {
	name      string
	config    *migrate.ServerConfig
	mcpClient *client.Client
	state     ServerState
	mu        sync.RWMutex
	// reconnectGate serializes connect: a one-slot channel rather than a
	// mutex, so a caller waiting for another's connection (up to its
	// 30 s handshake) still gives up when its own context ends.
	reconnectGate chan struct{}
	// transport carries every connection of this server, one after the
	// other (see newUpstreamTransport).
	transport *http.Transport
	// stopped is closed by Close: it ends a handshake in progress.
	stopped  chan struct{}
	stopOnce sync.Once
	logger   *slog.Logger
	// initResult is the InitializeResult of the current connection, from
	// mcp-go's own Initialize (the handshake is never sent as a tool call).
	initResult atomic.Pointer[InitializeResult]
	// generation counts successful (re)connections.
	generation atomic.Uint64
	// events receives this server's lifecycle events (set by the pool).
	events *eventHub
	// messages receives the notifications the server initiates (set by the
	// pool; issue #308). mcp-go's legacy SSE transport cannot receive
	// server-to-client requests, so none are declared to the server.
	messages *messageHub
	// conn records connection outcomes for Snapshot.
	conn connStatus
}

func NewSSEServer(name string, config *migrate.ServerConfig, logger *slog.Logger) *SSEServer {
	return &SSEServer{
		name:   name,
		config: config,
		state:  StateStarting,
		// Whatever this server logs is scrubbed of URL secrets and bounded.
		logger:        upstreamLogger(logger),
		reconnectGate: make(chan struct{}, 1),
		transport:     newUpstreamTransport(),
		stopped:       make(chan struct{}),
	}
}

// lockReconnect takes the connect gate, or gives up when ctx ends.
func (s *SSEServer) lockReconnect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.reconnectGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *SSEServer) unlockReconnect() { <-s.reconnectGate }

// failConnect records a failed connection attempt (a server closed
// meanwhile stays stopped, see setState).
func (s *SSEServer) failConnect() { s.setState(StateError) }

func (s *SSEServer) getState() ServerState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

// setState records state. StateStopped is final: a call or a lost-connection
// callback still running when the server is closed must not mark it
// disconnected, which the next request would take as "connect again".
func (s *SSEServer) setState(state ServerState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == StateStopped {
		return
	}
	s.state = state
}

func (s *SSEServer) buildClient() (*client.Client, error) {
	headers := make(map[string]string)
	if s.config.HTTP != nil && s.config.HTTP.Headers != nil {
		for k, v := range s.config.HTTP.Headers {
			headers[k] = v
		}
	}

	baseURL := s.config.HTTP.URL
	s.logger.Debug("sse_pool: creating SSE client", "server", s.name, "url", logURL(baseURL))

	// The server's own transport bounds the TCP connect phase (mcp-go's
	// default http.Client has no dial timeout, so a blackholed endpoint
	// would block Start for the OS TCP timeout) and is reused by every
	// reconnection. No http.Client.Timeout is set on purpose — that would
	// also kill the long-lived SSE stream.
	// The traceparent-injecting RoundTripper (issue #317) wraps it; see the
	// http_pool.go buildClient comment for why this is always installed,
	// and for the redirect policy.
	httpClient := &http.Client{
		Transport:     telemetry.WrapTransport(s.transport),
		CheckRedirect: oauthutil.SameOriginRedirectPolicy,
	}

	c, err := client.NewSSEMCPClient(baseURL, client.WithHeaders(headers), client.WithHTTPClient(httpClient),
		transport.WithSSELogger(transportLogger(s.logger, s.name, nil)))
	if err != nil {
		return nil, fmt.Errorf("sse_pool: create client: %w", err)
	}

	c.OnConnectionLost(func(err error) {
		// mcp-go invokes this handler on ANY read-loop exit, including the
		// deliberate Close() of a previous client generation, and it does so
		// asynchronously. Ignore callbacks from any client that is no longer
		// the current one, or a stale notification would clobber the state of
		// a freshly reconnected client and cause a reconnect storm.
		s.mu.RLock()
		current := s.mcpClient
		s.mu.RUnlock()
		if current != c {
			return
		}
		s.logger.Warn("sse_pool: connection lost", "server", s.name, "error", err)
		s.setState(StateDisconnected)
	})

	return c, nil
}

func (s *SSEServer) closeClient() {
	s.mu.Lock()
	c := s.mcpClient
	s.mcpClient = nil
	s.mu.Unlock()
	if c != nil {
		c.Close()
	}
}

func (s *SSEServer) connect(ctx context.Context) (*client.Client, error) {
	if err := s.lockReconnect(ctx); err != nil {
		return nil, fmt.Errorf("sse_pool: wait to connect %s: %w", s.name, err)
	}
	defer s.unlockReconnect()

	// Read the client and state under a single lock and use the locked local
	// from here on: returning s.mcpClient after unlocking races a concurrent
	// Close() (which does not hold reconnectMu) nil-ing and closing it.
	s.mu.RLock()
	current := s.mcpClient
	state := s.state
	s.mu.RUnlock()

	if state == StateStopped {
		// A deliberately closed server must never be resurrected by an
		// in-flight request racing shutdown.
		return nil, fmt.Errorf("sse_pool: server %s is closed", s.name)
	}

	if current != nil && state != StateDisconnected && state != StateError {
		return current, nil
	}

	s.closeClient()
	// The previous connection's keep-alive connections are of no use to
	// the next one's stream.
	s.transport.CloseIdleConnections()

	c, err := s.buildClient()
	if err != nil {
		s.failConnect()
		return nil, err
	}
	inbound := &inboundRequests{}
	c.OnNotification(remoteNotificationHandler(s.name, s.events, s.generation.Load, s.messages, func() *inboundRequests { return inbound }))

	s.logger.Debug("sse_pool: starting SSE client", "server", s.name)
	// Start's context must outlive this call: mcp-go's SSE transport binds its
	// reader loop to it, so canceling it here would drop the connection right
	// after Initialize. Start() enforces its own connect timeout internally.
	if err := c.Start(context.WithoutCancel(ctx)); err != nil {
		s.failConnect()
		c.Close()
		return nil, fmt.Errorf("sse_pool: start: %w", err)
	}

	s.logger.Debug("sse_pool: initializing SSE client", "server", s.name)
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// Close ends the handshake rather than waiting it out.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-s.stopped:
			cancel()
		case <-stopWatch:
		}
	}()
	initRes, err := c.Initialize(initCtx, mcpInitializeRequest(UpstreamClientCapabilities(s.config, transportAcceptsRequests(migrate.TransportSSE))))
	if err != nil {
		s.failConnect()
		c.Close()
		return nil, fmt.Errorf("sse_pool: initialize: %w", err)
	}

	// Publish the client only if the server was not closed (removed, or
	// the pool shut down) during Start and Initialize, in one step with
	// the state: Close does not take the connect gate, and a client stored
	// after it would keep a live stream to a server nobody owns anymore.
	s.mu.Lock()
	if s.state == StateStopped {
		s.mu.Unlock()
		c.Close()
		s.transport.CloseIdleConnections()
		return nil, fmt.Errorf("sse_pool: server %s is closed", s.name)
	}
	s.mcpClient = c
	s.state = StateRunning
	s.mu.Unlock()
	gen := s.generation.Add(1)
	s.initResult.Store(fromMCPInitializeResult(initRes, gen))
	s.events.emit(ServerEvent{Server: s.name, Kind: EventSessionStarted, Generation: gen})
	s.logger.Info("sse_pool: server initialized", "server", s.name)
	return c, nil
}

func (s *SSEServer) Initialize(ctx context.Context) error {
	_, err := s.ensureConnected(ctx)
	return err
}

// sessionMethod answers the session-level methods the pool owns instead of
// forwarding them as a tool call: `initialize` returns the stored result of
// the connection's handshake (performed by mcp-go's Initialize) and `ping`
// is a real MCP ping. handled is false for every other method.
func (s *SSEServer) sessionMethod(ctx context.Context, c *client.Client, method string) (json.RawMessage, bool, error) {
	switch method {
	case methodInitialize:
		return initializeResultJSON(s.initResult.Load()), true, nil
	case "ping":
		// Ping is deprecated for protocol 2026-07-28 (no ping RPC there);
		// on the revisions the proxy negotiates it is a real request.
		if err := c.Ping(ctx); err != nil { //nolint:staticcheck // SA1019: see above
			return nil, true, fmt.Errorf("sse_pool: ping: %w", err)
		}
		return json.RawMessage(`{}`), true, nil
	default:
		return nil, false, nil
	}
}

func (s *SSEServer) Close() error {
	// Stopped first: a connect in progress then discards its client
	// instead of publishing it after this returns.
	s.setState(StateStopped)
	s.stopOnce.Do(func() { close(s.stopped) })
	s.closeClient()
	s.transport.CloseIdleConnections()
	return nil
}

func (s *SSEServer) ListTools(ctx context.Context) ([]mcp.Tool, error) {
	c, err := s.ensureConnected(ctx)
	if err != nil {
		return nil, err
	}

	resp, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil && isTransportError(err) {
		s.logger.Warn("sse_pool: list tools failed, reconnecting", "server", s.name, "error", err)
		s.setState(StateDisconnected)
		c, rerr := s.ensureConnected(ctx)
		if rerr != nil {
			return nil, fmt.Errorf("sse_pool: reconnect: %w", rerr)
		}
		resp, err = c.ListTools(ctx, mcp.ListToolsRequest{})
	}
	if err != nil {
		return nil, fmt.Errorf("sse_pool: list tools: %w", err)
	}

	return resp.Tools, nil
}

func (s *SSEServer) CallTool(ctx context.Context, name string, args map[string]interface{}) (*mcp.CallToolResult, error) {
	c, err := s.ensureConnected(ctx)
	if err != nil {
		return nil, err
	}

	call := func(c *client.Client) (*mcp.CallToolResult, error) {
		return c.CallTool(ctx, mcp.CallToolRequest{
			Params: mcp.CallToolParams{
				Name:      name,
				Arguments: args,
			},
		})
	}

	result, err := call(c)
	if err != nil && isTransportError(err) {
		s.logger.Warn("sse_pool: call tool failed, reconnecting", "server", s.name, "tool", name, "error", err)
		s.setState(StateDisconnected)
		c, rerr := s.ensureConnected(ctx)
		if rerr != nil {
			return nil, fmt.Errorf("sse_pool: reconnect: %w", rerr)
		}
		result, err = call(c)
	}
	if err != nil {
		return nil, fmt.Errorf("sse_pool: call tool: %w", err)
	}

	return result, nil
}

type SSEPool struct {
	servers      map[string]*SSEServer
	mu           sync.RWMutex
	logger       *slog.Logger
	ctx          context.Context
	cancel       context.CancelFunc
	rateLimiters *serverRateLimiters
	events       eventHub
	messages     messageHub
}

func NewSSEPool(logger *slog.Logger) *SSEPool {
	if logger == nil {
		logger = slog.Default()
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &SSEPool{
		servers:      make(map[string]*SSEServer),
		logger:       upstreamLogger(logger),
		ctx:          ctx,
		cancel:       cancel,
		rateLimiters: newServerRateLimiters(),
	}
}

func (p *SSEPool) StartServer(ctx context.Context, config *migrate.ServerConfig) error {
	if config.HTTP == nil || config.HTTP.URL == "" {
		return fmt.Errorf("sse_pool: HTTP config is required")
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if _, exists := p.servers[config.Name]; exists {
		p.logger.Debug("sse_pool: server already exists", "name", config.Name)
		return nil
	}

	server := NewSSEServer(config.Name, config, p.logger)
	server.events = &p.events
	server.messages = &p.messages
	p.servers[config.Name] = server

	// Off by default; only enabled when the config sets rate_limit with a
	// positive requests_per_second (see pkg/pool/ratelimit.go).
	p.rateLimiters.set(config.Name, config.RateLimit)

	p.logger.Info("sse_pool: server created", "name", config.Name, "url", logURL(config.HTTP.URL))
	warnCleartextCredentials(p.logger, "sse_pool", config)

	go func() {
		initCtx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
		defer cancel()
		if err := server.Initialize(initCtx); err != nil {
			p.logger.Warn("sse_pool: failed to initialize server", "name", config.Name, "error", err)
		}
	}()

	return nil
}

func (p *SSEPool) ListServers() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()

	names := make([]string, 0, len(p.servers))
	for name := range p.servers {
		names = append(names, name)
	}
	return names
}

func (p *SSEPool) GetServerState(name string) (ServerState, error) {
	p.mu.RLock()
	server, exists := p.servers[name]
	p.mu.RUnlock()

	if !exists {
		return "", fmt.Errorf("sse_pool: server %s not found", name)
	}

	return server.getState(), nil
}

// GetServerTransport reports the transport this server is configured with.
// It always returns "sse" for an SSEPool member.
func (p *SSEPool) GetServerTransport(name string) (string, error) {
	p.mu.RLock()
	_, exists := p.servers[name]
	p.mu.RUnlock()

	if !exists {
		return "", fmt.Errorf("sse_pool: server %s not found", name)
	}
	return "sse", nil
}

func (p *SSEPool) SendRequest(ctx context.Context, serverName string, req *proxy.JSONRPCRequest, timeout time.Duration) (*proxy.JSONRPCResponse, error) {
	p.mu.RLock()
	server, exists := p.servers[serverName]
	p.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("sse_pool: server %s not found", serverName)
	}

	ctx, cancel := boundedContext(ctx, timeout)
	defer cancel()
	if err := p.rateLimiters.wait(ctx, serverName, req.Method); err != nil {
		return nil, fmt.Errorf("sse_pool: %w", err)
	}

	c, err := server.ensureConnected(ctx)
	if err != nil {
		return nil, err
	}
	if result, handled, err := server.sessionMethod(ctx, c, req.Method); handled {
		if err != nil {
			return nil, err
		}
		return &proxy.JSONRPCResponse{JSONRPC: "2.0", Result: result, ID: req.ID}, nil
	}
	if forwardsRaw(req.Method) {
		result, rpcErr, err := relayRaw(ctx, server, "sse_pool", req.Method, req.Params)
		if err != nil {
			return nil, err
		}
		return &proxy.JSONRPCResponse{JSONRPC: "2.0", Result: result, Error: rpcErr, ID: req.ID}, nil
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

func (p *SSEPool) SendRequestToServer(ctx context.Context, name string, method string, params json.RawMessage, timeout time.Duration) (*Response, error) {
	return p.SendRequestToServerWithID(ctx, name, method, params, timeout, 1)
}

func (p *SSEPool) SendRequestToServerWithID(ctx context.Context, name string, method string, params json.RawMessage, timeout time.Duration, id int) (*Response, error) {
	p.mu.RLock()
	server, exists := p.servers[name]
	p.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("sse_pool: server %s not found", name)
	}

	ctx, cancel := boundedContext(ctx, timeout)
	defer cancel()
	if err := p.rateLimiters.wait(ctx, name, method); err != nil {
		return nil, fmt.Errorf("sse_pool: %w", err)
	}

	c, err := server.ensureConnected(ctx)
	if err != nil {
		return nil, err
	}

	if result, handled, err := server.sessionMethod(ctx, c, method); handled {
		if err != nil {
			return nil, err
		}
		return &Response{Result: result, ID: id}, nil
	}

	if forwardsRaw(method) {
		result, rpcErr, err := relayRaw(ctx, server, "sse_pool", method, params)
		if err != nil {
			return nil, err
		}
		return &Response{Result: result, Error: rpcErr, ID: id}, nil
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
func (p *SSEPool) SendServerNotification(ctx context.Context, name string, method string, params map[string]interface{}) error {
	p.mu.RLock()
	server, exists := p.servers[name]
	p.mu.RUnlock()
	if !exists {
		return fmt.Errorf("sse_pool: server %s not found", name)
	}
	c, err := server.ensureConnected(ctx)
	if err != nil {
		return err
	}
	return sendRemoteNotification(ctx, c, method, params)
}

// SetServerMessageHandler registers the handler that receives the
// notifications every server initiates (progress, resource updates, ...).
func (p *SSEPool) SetServerMessageHandler(h ServerMessageHandler) {
	p.messages.set(h)
}

func (p *SSEPool) RestartServer(ctx context.Context, name string) error {
	p.mu.RLock()
	server, exists := p.servers[name]
	p.mu.RUnlock()

	if !exists {
		return fmt.Errorf("sse_pool: server %s not found", name)
	}

	server.setState(StateDisconnected)
	if err := server.Initialize(ctx); err != nil {
		p.logger.Error("sse_pool: restart failed", "name", name, "error", err)
		return err
	}
	p.logger.Info("sse_pool: server restarted", "name", name)
	return nil
}

// SetServerEventHandler registers the handler that receives every server's
// lifecycle events (new connection, tools/list_changed).
func (p *SSEPool) SetServerEventHandler(fn ServerEventHandler) {
	p.events.set(fn)
}

// ServerInitializeResult returns the InitializeResult of the named server's
// current connection.
func (p *SSEPool) ServerInitializeResult(name string) (*InitializeResult, bool) {
	p.mu.RLock()
	server, exists := p.servers[name]
	p.mu.RUnlock()
	if !exists {
		return nil, false
	}
	res := server.initResult.Load()
	return res, res != nil
}

func (p *SSEPool) Close() error {
	p.cancel()

	p.mu.Lock()
	defer p.mu.Unlock()

	for _, server := range p.servers {
		server.Close()
	}
	p.servers = make(map[string]*SSEServer)
	return nil
}

func (p *SSEPool) ServerCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.servers)
}

func (p *SSEPool) HasServer(name string) bool {
	p.mu.RLock()
	_, exists := p.servers[name]
	p.mu.RUnlock()
	return exists
}
