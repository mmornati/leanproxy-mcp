package pool

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/registry"
)

// transportPool is what the stdio, HTTP and SSE pools have in common.
type transportPool interface {
	HasServer(name string) bool
	ListServers() []string
	StartServer(ctx context.Context, config *migrate.ServerConfig) error
	RestartServer(ctx context.Context, name string) error
	RemoveServer(name string) error
	GetServerState(name string) (ServerState, error)
	GetServerTransport(name string) (string, error)
	ServerInitializeResult(name string) (*InitializeResult, bool)
	SendRequestToServer(ctx context.Context, name string, method string, params json.RawMessage, timeout time.Duration) (*Response, error)
	SendRequestToServerWithID(ctx context.Context, name string, method string, params json.RawMessage, timeout time.Duration, id int) (*Response, error)
	SendServerNotification(ctx context.Context, name string, method string, params map[string]interface{}) error
	SetServerMessageHandler(h ServerMessageHandler)
	SetServerEventHandler(fn ServerEventHandler)
	Close() error
}

// remotePool is a transportPool whose servers are reached over the network
// (HTTP, SSE).
type remotePool interface {
	transportPool
	connStatusOf(name string) *connStatus
}

var (
	_ transportPool = (*StdioPool)(nil)
	_ remotePool    = (*HTTPClientPool)(nil)
	_ remotePool    = (*SSEPool)(nil)
)

// UnifiedPool presents the servers of every transport as one pool.
type UnifiedPool struct {
	stdioPool *StdioPool
	httpPool  *HTTPClientPool
	ssePool   *SSEPool
	// pools are the ones above that are set, in that order.
	pools  []transportPool
	logger *slog.Logger
	// calls counts the requests sent to the remote (HTTP/SSE) servers,
	// for Snapshot; the stdio pool keeps its own counters.
	calls callRecorder
}

func NewUnifiedPool(stdio *StdioPool, http *HTTPClientPool, sse *SSEPool, logger *slog.Logger) *UnifiedPool {
	p := &UnifiedPool{stdioPool: stdio, httpPool: http, ssePool: sse, logger: logger}
	if stdio != nil {
		p.pools = append(p.pools, stdio)
	}
	if http != nil {
		p.pools = append(p.pools, http)
	}
	if sse != nil {
		p.pools = append(p.pools, sse)
	}
	return p
}

// owner returns the pool a server name belongs to, nil when there is none.
// It is resolved once per call by membership (not by trying pools in order
// and falling through on error) so a real error from the owning pool - a
// timeout, a rate limit, an upstream tool error - is returned to the caller
// instead of being masked by "not found" errors from pools that were never
// asked about that server.
func (p *UnifiedPool) owner(name string) transportPool {
	for _, tp := range p.pools {
		if tp.HasServer(name) {
			return tp
		}
	}
	return nil
}

func (p *UnifiedPool) ListServers() []string {
	var servers []string
	for _, tp := range p.pools {
		servers = append(servers, tp.ListServers()...)
	}
	return servers
}

func (p *UnifiedPool) GetServerState(name string) (ServerState, error) {
	tp := p.owner(name)
	if tp == nil {
		return "", fmt.Errorf("server %s not found in any pool", name)
	}
	state, err := tp.GetServerState(name)
	if err != nil {
		return "", fmt.Errorf("unified_pool: %w", err)
	}
	return state, nil
}

// GetServerTransport reports which transport ("stdio", "http" or "sse")
// owns the named server.
func (p *UnifiedPool) GetServerTransport(name string) (string, error) {
	tp := p.owner(name)
	if tp == nil {
		return "", fmt.Errorf("server %s not found in any pool", name)
	}
	return tp.GetServerTransport(name)
}

func (p *UnifiedPool) SendRequestToServer(ctx context.Context, name string, method string, params json.RawMessage, timeout time.Duration) (*Response, error) {
	return p.send(name, func(tp transportPool) (*Response, error) {
		return tp.SendRequestToServer(ctx, name, method, params, timeout)
	})
}

func (p *UnifiedPool) SendRequestToServerWithID(ctx context.Context, name string, method string, params json.RawMessage, timeout time.Duration, id int) (*Response, error) {
	return p.send(name, func(tp transportPool) (*Response, error) {
		return tp.SendRequestToServerWithID(ctx, name, method, params, timeout, id)
	})
}

// send runs call on the pool that owns name, counting it for Snapshot when
// that pool does not do so itself.
func (p *UnifiedPool) send(name string, call func(transportPool) (*Response, error)) (*Response, error) {
	tp := p.owner(name)
	if tp == nil {
		return nil, fmt.Errorf("server %s not found in any pool", name)
	}
	done := func(*Response, error) {}
	if _, remote := tp.(remotePool); remote {
		done = p.calls.begin(name)
	}
	resp, err := call(tp)
	done(resp, err)
	if err != nil {
		return nil, fmt.Errorf("unified_pool: %w", err)
	}
	return resp, nil
}

func (p *UnifiedPool) RestartServer(ctx context.Context, name string) error {
	tp := p.owner(name)
	if tp == nil {
		return fmt.Errorf("server %s not found", name)
	}
	if err := tp.RestartServer(ctx, name); err != nil {
		return fmt.Errorf("unified_pool: %w", err)
	}
	return nil
}

func (p *UnifiedPool) SendServerNotification(ctx context.Context, name string, method string, params map[string]interface{}) error {
	tp := p.owner(name)
	if tp == nil {
		return fmt.Errorf("server %s not found", name)
	}
	if err := tp.SendServerNotification(ctx, name, method, params); err != nil {
		return fmt.Errorf("unified_pool: %w", err)
	}
	return nil
}

// ServerInitializeResult returns the stored InitializeResult of the named
// server's current session, whatever its transport.
func (p *UnifiedPool) ServerInitializeResult(name string) (*InitializeResult, bool) {
	tp := p.owner(name)
	if tp == nil {
		return nil, false
	}
	return tp.ServerInitializeResult(name)
}

// SetServerMessageHandler registers h with every underlying pool.
func (p *UnifiedPool) SetServerMessageHandler(h ServerMessageHandler) {
	for _, tp := range p.pools {
		tp.SetServerMessageHandler(h)
	}
}

// SetServerEventHandler registers fn with every underlying pool.
func (p *UnifiedPool) SetServerEventHandler(fn ServerEventHandler) {
	for _, tp := range p.pools {
		tp.SetServerEventHandler(fn)
	}
}

func (p *UnifiedPool) Close() error {
	for _, tp := range p.pools {
		_ = tp.Close()
	}
	return nil
}

// Snapshot returns the runtime state of the named server.
func (p *UnifiedPool) Snapshot(name string) (ServerSnapshot, bool) {
	tp := p.owner(name)
	if tp == nil {
		return ServerSnapshot{}, false
	}
	snap := ServerSnapshot{Name: name}
	snap.Transport, _ = tp.GetServerTransport(name)
	snap.State, _ = tp.GetServerState(name)
	snap.applyInit(tp.ServerInitializeResult(name))
	if remote, ok := tp.(remotePool); ok {
		p.applyRemote(&snap, remote.connStatusOf(name))
		return snap, true
	}
	stats, _ := p.stdioPool.GetServerStats(name)
	snap.Requests = stats.RequestCount
	snap.Errors = stats.ErrorCount
	snap.AvgLatencyMs = stats.AvgLatencyMs
	snap.InFlight = stats.InFlight
	snap.LastRequestAt = stats.LastRequestAt
	snap.LastError = stats.LastError
	snap.LastErrorAt = stats.LastErrorAt
	snap.PID = stats.PID
	snap.StartedAt = stats.StartedAt
	snap.RestartCount = stats.RestartCount
	snap.RecentStderr = p.stdioPool.ServerRecentStderr(name)
	// The stored initialize result outlives a crash; only a completed
	// handshake of the current process counts.
	snap.Initialized = p.stdioPool.IsServerMCPInitialized(name)
	return snap, true
}

func (p *UnifiedPool) applyRemote(snap *ServerSnapshot, conn *connStatus) {
	calls := p.calls.get(snap.Name)
	snap.Requests = calls.requests
	snap.Errors = calls.errors
	snap.InFlight = calls.inFlight
	snap.LastRequestAt = calls.lastRequestAt
	if calls.requests > 0 {
		snap.AvgLatencyMs = float64(calls.totalLatency.Milliseconds()) / float64(calls.requests)
	}
	snap.LastError, snap.LastErrorAt = calls.lastErr, calls.lastErrAt
	if conn != nil {
		connErr, connErrAt, connectedAt := conn.snapshot()
		snap.ConnectedAt = connectedAt
		snap.LastError, snap.LastErrorAt = later(snap.LastError, snap.LastErrorAt, connErr, connErrAt)
	}
	// Only a live connection is "initialized": the stored result is that
	// of the last successful one.
	if snap.State != StateRunning {
		snap.Initialized = false
	}
}

// Snapshots returns the runtime state of every server, sorted by name.
func (p *UnifiedPool) Snapshots() []ServerSnapshot {
	names := p.ListServers()
	sort.Strings(names)
	out := make([]ServerSnapshot, 0, len(names))
	for _, name := range names {
		if snap, ok := p.Snapshot(name); ok {
			out = append(out, snap)
		}
	}
	return out
}

// StartServer adds a server to the pool that owns its transport. Starting
// a name that is already in a pool is an error: remove it first.
func (p *UnifiedPool) StartServer(ctx context.Context, config *migrate.ServerConfig) error {
	if config == nil || config.Name == "" {
		return fmt.Errorf("unified_pool: server name required")
	}
	if p.owner(config.Name) != nil {
		return fmt.Errorf("unified_pool: server %s already exists", config.Name)
	}
	switch config.Transport {
	case registry.TransportStdio:
		if config.Stdio == nil {
			return fmt.Errorf("unified_pool: server %s has no stdio block", config.Name)
		}
		return p.stdioPool.StartServer(ctx, config)
	case registry.TransportHTTP:
		return p.httpPool.StartServer(ctx, config)
	case registry.TransportSSE:
		if p.ssePool == nil {
			return fmt.Errorf("unified_pool: no SSE pool for server %s", config.Name)
		}
		return p.ssePool.StartServer(ctx, config)
	default:
		return fmt.Errorf("unified_pool: server %s has unknown transport %q", config.Name, config.Transport)
	}
}

// RemoveServer stops the named server and forgets it. In-flight calls to
// it fail; later calls get "not found".
func (p *UnifiedPool) RemoveServer(name string) error {
	tp := p.owner(name)
	if tp == nil {
		return fmt.Errorf("unified_pool: server %s not found", name)
	}
	p.calls.forget(name)
	return tp.RemoveServer(name)
}
