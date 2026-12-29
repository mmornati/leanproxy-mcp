package pool

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/stretchr/testify/require"
)

// connCounter counts the connections a test server holds open.
type connCounter struct {
	mu   sync.Mutex
	open map[net.Conn]struct{}
}

func (c *connCounter) track(conn net.Conn, state http.ConnState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		c.open = make(map[net.Conn]struct{})
	}
	switch state {
	case http.StateNew:
		c.open[conn] = struct{}{}
	case http.StateClosed, http.StateHijacked:
		delete(c.open, conn)
	}
}

func (c *connCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.open)
}

// gatedSSEUpstream is an mcp-go SSE server whose message endpoint (the
// POSTs, so the initialize handshake) waits while the gate is shut.
type gatedSSEUpstream struct {
	*httptest.Server
	conns connCounter

	mu      sync.Mutex
	gate    chan struct{} // nil: open
	waiting chan struct{} // receives when a POST reached a shut gate
}

func newGatedSSEUpstream(t *testing.T) *gatedSSEUpstream {
	t.Helper()
	u := &gatedSSEUpstream{waiting: make(chan struct{}, 16)}
	inner := mcpserver.NewSSEServer(newTestMCPServer())
	u.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			u.mu.Lock()
			gate := u.gate
			u.mu.Unlock()
			if gate != nil {
				u.waiting <- struct{}{}
				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
			}
		}
		inner.ServeHTTP(w, r)
	}))
	u.Config.ConnState = u.conns.track
	u.Start()
	t.Cleanup(func() {
		u.open()
		u.CloseClientConnections()
		u.Close()
	})
	return u
}

func (u *gatedSSEUpstream) shut() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.gate == nil {
		u.gate = make(chan struct{})
	}
}

func (u *gatedSSEUpstream) open() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.gate != nil {
		close(u.gate)
		u.gate = nil
	}
}

func (u *gatedSSEUpstream) config(name string) *migrate.ServerConfig {
	return &migrate.ServerConfig{Name: name, HTTP: &migrate.HTTPConfig{URL: u.URL + "/sse"}}
}

// A server that flaps must not leave the keep-alive connections of every
// past connection open: one transport serves them all, and its idle
// connections are closed when a connection is replaced.
func TestSSEServerReconnectsDoNotLeakConnections(t *testing.T) {
	upstream := newGatedSSEUpstream(t)
	server := NewSSEServer("flappy", upstream.config("flappy"), nil)
	defer server.Close()
	transport := server.transport
	require.NotNil(t, transport)
	require.Positive(t, transport.IdleConnTimeout, "idle connections must expire")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const reconnects = 8
	for i := 0; i < reconnects; i++ {
		server.setState(StateDisconnected)
		_, err := server.ListTools(ctx)
		require.NoError(t, err, "connection %d", i)
	}
	require.Same(t, transport, server.transport, "the transport must be reused across reconnections")

	// One connection for the stream, one at most kept alive for the POSTs.
	require.Eventually(t, func() bool { return upstream.conns.count() <= 2 }, 5*time.Second, 20*time.Millisecond,
		"%d connections still open after %d reconnections", upstream.conns.count(), reconnects)

	require.NoError(t, server.Close())
	require.Eventually(t, func() bool { return upstream.conns.count() == 0 }, 5*time.Second, 20*time.Millisecond,
		"%d connections still open after Close", upstream.conns.count())
}

// Close (RemoveServer, pool shutdown) during the handshake of a connection
// in progress: the connection must be dropped, not published afterwards.
func TestSSEServerClosedDuringHandshakeStaysClosed(t *testing.T) {
	upstream := newGatedSSEUpstream(t)
	upstream.shut()
	pool := NewSSEPool(nil)
	defer pool.Close()
	// Registered by hand: StartServer would connect in the background.
	server := NewSSEServer("removed", upstream.config("removed"), nil)
	server.events, server.messages = &pool.events, &pool.messages
	pool.mu.Lock()
	pool.servers["removed"] = server
	pool.mu.Unlock()

	connected := make(chan error, 1)
	go func() {
		_, err := server.ensureConnected(context.Background())
		connected <- err
	}()
	select {
	case <-upstream.waiting: // the initialize request is in flight
	case <-time.After(10 * time.Second):
		t.Fatal("the handshake never reached the upstream")
	}

	require.NoError(t, pool.RemoveServer("removed"))
	// Close ends the handshake: the connect does not wait out its 30 s.
	select {
	case err := <-connected:
		require.Error(t, err, "a server removed during its handshake connected anyway")
	case <-time.After(5 * time.Second):
		t.Fatal("connect kept waiting for the handshake of a removed server")
	}
	// Even when the upstream answers after all, nothing is resurrected.
	upstream.open()
	require.Equal(t, StateStopped, server.getState())
	server.mu.RLock()
	client := server.mcpClient
	server.mu.RUnlock()
	require.Nil(t, client, "a live client was left on a removed server")
	require.Eventually(t, func() bool { return upstream.conns.count() == 0 }, 5*time.Second, 20*time.Millisecond,
		"%d connections still open to a removed server", upstream.conns.count())

	_, err := server.ensureConnected(context.Background())
	require.ErrorContains(t, err, "closed")
}

// The handshake answering just as Close runs is the original race: the
// client must not be stored once the server is stopped.
func TestSSEServerHandshakeFinishingAfterCloseIsDiscarded(t *testing.T) {
	for i := 0; i < 20; i++ {
		upstream := newGatedSSEUpstream(t)
		server := NewSSEServer("race", upstream.config("race"), nil)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = server.ensureConnected(ctx)
		}()
		time.Sleep(time.Duration(i) * time.Millisecond / 2)
		require.NoError(t, server.Close())
		<-done
		cancel()
		require.Equal(t, StateStopped, server.getState(), "iteration %d", i)
		server.mu.RLock()
		client := server.mcpClient
		server.mu.RUnlock()
		require.Nil(t, client, "iteration %d: a client outlived Close", i)
	}
}

// A caller waiting for another caller's connection gives up with its own
// context instead of sitting behind a mutex for the whole handshake.
func TestSSEServerConnectWaitHonorsContext(t *testing.T) {
	upstream := newGatedSSEUpstream(t)
	upstream.shut()
	server := NewSSEServer("slow", upstream.config("slow"), nil)
	defer server.Close()

	first := make(chan error, 1)
	go func() {
		_, err := server.ensureConnected(context.Background())
		first <- err
	}()
	select {
	case <-upstream.waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("the handshake never reached the upstream")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := server.ensureConnected(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 3*time.Second, "the waiter ignored its context")

	upstream.open()
	require.NoError(t, <-first)
}

// busyHTTPServers registers n servers whose close has to wait for a call in
// flight; release ends the calls.
func busyHTTPServers(t *testing.T, pool *HTTPClientPool, n int) (release func()) {
	t.Helper()
	releases := make([]func(), 0, n)
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("busy-%d", i)
		server := NewHTTPClientServer(name, &migrate.ServerConfig{Name: name, HTTP: &migrate.HTTPConfig{URL: "http://127.0.0.1:1/mcp"}}, nil)
		done, err := server.beginActivity()
		require.NoError(t, err)
		releases = append(releases, done)
		pool.mu.Lock()
		pool.servers[name] = server
		pool.mu.Unlock()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for _, r := range releases {
				r()
			}
		})
	}
}

func TestHTTPClientPoolCloseIsConcurrentAndLockFree(t *testing.T) {
	pool := NewHTTPClientPool(nil)
	const servers = 6
	const callTime = 400 * time.Millisecond
	release := busyHTTPServers(t, pool, servers)
	defer release()
	// The calls in flight all end after callTime.
	go func() {
		time.Sleep(callTime)
		release()
	}()

	closed := make(chan error, 1)
	start := time.Now()
	go func() { closed <- pool.Close() }()

	// While the servers drain, readers of the pool are not blocked.
	time.Sleep(callTime / 4)
	read := make(chan int, 1)
	go func() { read <- pool.ServerCount() }()
	select {
	case <-read:
	case <-time.After(callTime / 2):
		t.Fatal("ServerCount blocked while the pool was closing: Close holds the pool lock")
	}
	// Every server is draining at the same time, not one after the other.
	draining := 0
	pool.mu.RLock()
	for _, s := range pool.servers {
		s.activityMu.Lock()
		if s.draining {
			draining++
		}
		s.activityMu.Unlock()
	}
	pool.mu.RUnlock()
	require.Equal(t, servers, draining, "servers are closed one after the other")

	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	require.Less(t, time.Since(start), callTime*3)
	require.Zero(t, pool.ServerCount())
}

func TestHTTPClientPoolCloseIsBounded(t *testing.T) {
	prev := httpPoolCloseTimeout
	httpPoolCloseTimeout = 200 * time.Millisecond
	defer func() { httpPoolCloseTimeout = prev }()

	pool := NewHTTPClientPool(nil)
	release := busyHTTPServers(t, pool, 3)
	defer release()
	idle := NewHTTPClientServer("idle", &migrate.ServerConfig{Name: "idle", HTTP: &migrate.HTTPConfig{URL: "http://127.0.0.1:1/mcp"}}, nil)
	pool.mu.Lock()
	pool.servers["idle"] = idle
	pool.mu.Unlock()

	start := time.Now()
	err := pool.Close()
	require.Less(t, time.Since(start), 5*time.Second, "Close waited for calls that never end")
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "did not close within"), err.Error())
	require.Contains(t, err.Error(), "busy-0")
	// What closed is gone; what did not is still there to be closed again.
	require.False(t, pool.HasServer("idle"))
	require.Equal(t, 3, pool.ServerCount())

	release()
	httpPoolCloseTimeout = prev
	require.Eventually(t, func() bool { return pool.Close() == nil && pool.ServerCount() == 0 }, 10*time.Second, 50*time.Millisecond)
}
