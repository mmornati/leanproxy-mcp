// Package streamhttp is LeanProxy's own MCP Streamable HTTP front end
// (issue #309): one shared local gateway that any number of MCP clients
// reach by URL, instead of every IDE spawning its own `server run --stdio`
// process with its own child servers.
//
// It speaks the Streamable HTTP transport of the MCP revisions LeanProxy
// negotiates (2025-03-26, 2025-06-18, 2025-11-25) on a single endpoint:
//
//   - POST carries one client message (or, for 2025-03-26 sessions, a
//     batch). Requests are answered with application/json, or with a
//     text/event-stream when server-to-client messages (progress,
//     elicitation, ...) must go out before the answer; notifications and
//     responses get 202 Accepted.
//   - GET opens the session's server-initiated SSE stream (list changes,
//     resource updates, and server-to-client requests with no request of
//     their own).
//   - DELETE ends the session.
//
// Every message goes through the same *mcp.Handler — and so the same
// middleware chain (redaction, injection guard, response cache, tool
// pinning, per-tool policy, telemetry) — as the stdio front end. Each
// Mcp-Session-Id maps to one mcp.ClientSession: its negotiated protocol
// version, declared capabilities and server-to-client requests.
//
// Security (see Options and docs/security.md): loopback bind by default
// and a refusal to bind elsewhere without a token; Host and Origin
// validation against DNS rebinding and cross-site requests (pkg/httpsec);
// bearer-token auth compared in constant time; unguessable session ids
// bound to the credential that created them, capped in number and expired
// when idle; request body, header, read and write limits; and a cap on the
// requests handled at once.
//
// Resumability (Last-Event-ID) is not supported: events carry no id and a
// reconnecting GET stream starts afresh.
package streamhttp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/httpsec"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
)

// Transport headers.
const (
	HeaderSessionID       = "Mcp-Session-Id"
	HeaderProtocolVersion = "Mcp-Protocol-Version"
	headerLastEventID     = "Last-Event-Id"
)

// Defaults for the zero values of Options.
const (
	DefaultEndpoint           = "/mcp"
	DefaultMaxBodyBytes       = 64 << 20
	DefaultMaxSessions        = 256
	DefaultSessionIdleTimeout = 30 * time.Minute
	DefaultMaxConcurrent      = 64
	DefaultReadHeaderTimeout  = 10 * time.Second
	DefaultReadTimeout        = 60 * time.Second
	DefaultWriteTimeout       = 30 * time.Second
	DefaultIdleTimeout        = 120 * time.Second
	DefaultHeartbeat          = 25 * time.Second
	// ChallengePath is where a local client asks the listener to prove
	// that it knows the bearer token, before sending the token to it (see
	// Proof). It is outside the MCP endpoint, needs no token and exists
	// only on a loopback connection.
	ChallengePath = "/.well-known/leanproxy/challenge"
	// ChallengeNonceBytes is the size of the client's nonce.
	ChallengeNonceBytes = 32
	// smallBodyBytes is the largest POST body read without a session and
	// without a slot of the large-body limiter: an initialize request and
	// ordinary calls are far smaller.
	smallBodyBytes = 1 << 20
	// largeBodySlots is how many bodies above smallBodyBytes are read and
	// decoded at once, so parallel uploads cannot each hold MaxBodyBytes
	// of memory while they come in.
	largeBodySlots = 4
	// queueFactor times MaxConcurrent requests may wait for a slot; more
	// are answered 503.
	queueFactor = 4
	// maxHeaderBytes bounds the request headers (net/http's default is
	// 1 MiB; MCP requests carry a handful of short headers).
	maxHeaderBytes = 64 << 10
)

// Handler is what the front end needs from *mcp.Handler.
type Handler interface {
	HandleRequest(ctx context.Context, req *mcp.Request) (*mcp.Response, error)
	OpenSession(notify mcp.NotifyFunc) (*mcp.ClientSession, func())
}

// Options configures a Server. Zero values mean the defaults above.
type Options struct {
	// Addr is the "host:port" to listen on. Required.
	Addr string
	// Endpoint is the MCP endpoint path (DefaultEndpoint).
	Endpoint string
	// Token is the bearer token every request must present. Empty
	// disables authentication, which New only accepts on a loopback Addr.
	Token string
	// AllowedHosts are Host header values accepted beyond the bind host
	// and the loopback names (see httpsec.AllowedHosts).
	AllowedHosts []string
	// AllowedOrigins are the browser origins ("https://app.example")
	// allowed beyond the server's own. Requests without an Origin header
	// (every non-browser client) are not affected.
	AllowedOrigins []string
	// MaxBodyBytes caps one POST body.
	MaxBodyBytes int64
	// MaxSessions caps the sessions open at once. An initialize beyond it
	// ends the least recently active session that has nothing in flight;
	// it gets 503 only when every session is in use.
	MaxSessions int
	// SessionIdleTimeout ends a session with no request in flight and no
	// GET stream open for this long.
	SessionIdleTimeout time.Duration
	// MaxConcurrent caps the client requests handled at once, across
	// sessions; more wait for a slot.
	MaxConcurrent int
	// ReadHeaderTimeout, ReadTimeout (the whole POST body), WriteTimeout
	// (each write) and IdleTimeout (keep-alive) bound slow clients.
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	// Heartbeat is the interval of the SSE keep-alive comments on a GET
	// stream.
	Heartbeat time.Duration
	Logger    *slog.Logger
}

func (o *Options) setDefaults() {
	if o.Endpoint == "" {
		o.Endpoint = DefaultEndpoint
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if o.MaxSessions <= 0 {
		o.MaxSessions = DefaultMaxSessions
	}
	if o.SessionIdleTimeout <= 0 {
		o.SessionIdleTimeout = DefaultSessionIdleTimeout
	}
	if o.MaxConcurrent <= 0 {
		o.MaxConcurrent = DefaultMaxConcurrent
	}
	if o.ReadHeaderTimeout <= 0 {
		o.ReadHeaderTimeout = DefaultReadHeaderTimeout
	}
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = DefaultReadTimeout
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = DefaultWriteTimeout
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = DefaultIdleTimeout
	}
	if o.Heartbeat <= 0 {
		o.Heartbeat = DefaultHeartbeat
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
}

// Server is a running Streamable HTTP front end.
type Server struct {
	h              Handler
	opts           Options
	logger         *slog.Logger
	allowedOrigins map[string]struct{}
	sem            chan struct{}
	// bodySem limits the large POST bodies being read (largeBodySlots).
	bodySem chan struct{}
	// admitted counts the client requests running or waiting for a slot
	// of sem (see admit).
	admitted atomic.Int64

	ln      net.Listener
	httpSrv *http.Server

	mu       sync.Mutex
	sessions map[string]*session
	closing  bool

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// ErrUnauthenticatedExposure is returned by New for a non-loopback Addr
// without a Token.
var ErrUnauthenticatedExposure = errors.New("refusing to serve MCP over HTTP on a non-loopback address without a bearer token")

// CheckOptions validates the exposure settings of opts: a listen address,
// and a token unless it binds a loopback interface only.
func CheckOptions(opts Options) error {
	if opts.Addr == "" {
		return errors.New("streamhttp: listen address is required")
	}
	if _, _, err := net.SplitHostPort(opts.Addr); err != nil {
		return fmt.Errorf("streamhttp: invalid listen address %q: %w", opts.Addr, err)
	}
	if opts.Token == "" && !httpsec.IsLoopbackBindAddr(opts.Addr) {
		return fmt.Errorf("%w (%s)", ErrUnauthenticatedExposure, opts.Addr)
	}
	return nil
}

// New validates opts and returns a Server that is not listening yet.
func New(h Handler, opts Options) (*Server, error) {
	if h == nil {
		return nil, errors.New("streamhttp: nil handler")
	}
	if err := CheckOptions(opts); err != nil {
		return nil, err
	}
	opts.setDefaults()
	return &Server{
		h:              h,
		opts:           opts,
		logger:         opts.Logger,
		allowedOrigins: httpsec.OriginSet(opts.AllowedOrigins),
		sem:            make(chan struct{}, opts.MaxConcurrent),
		bodySem:        make(chan struct{}, largeBodySlots),
		sessions:       make(map[string]*session),
		stop:           make(chan struct{}),
	}, nil
}

// Start listens on Addr and serves in the background.
func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.opts.Addr)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Serve serves in the background on ln, a listener the caller already
// bound on Addr (so it can claim the port before doing anything costly).
// The server owns ln from here on: it is closed by Shutdown, and on error.
func (s *Server) Serve(ln net.Listener) error {
	host, _, err := net.SplitHostPort(s.opts.Addr)
	if err != nil {
		_ = ln.Close()
		return err
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return err
	}
	s.ln = ln
	s.httpSrv = &http.Server{
		Handler:           s.routes(httpsec.AllowedHosts(host, port, s.opts.AllowedHosts)),
		ReadHeaderTimeout: s.opts.ReadHeaderTimeout,
		IdleTimeout:       s.opts.IdleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		// ReadTimeout and WriteTimeout are per request here (the POST
		// body, each SSE write): server-wide values would cut long
		// calls and GET streams.
		ErrorLog: slog.NewLogLogger(s.logger.Handler(), slog.LevelDebug),
	}
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("streamable HTTP front end stopped", "error", err)
		}
	}()
	go func() {
		defer s.wg.Done()
		s.sweep()
	}()
	return nil
}

// Addr returns the address the server listens on ("host:port").
func (s *Server) Addr() string {
	if s.ln == nil {
		return s.opts.Addr
	}
	return s.ln.Addr().String()
}

// URL returns the MCP endpoint URL.
func (s *Server) URL() string {
	return "http://" + s.Addr() + s.opts.Endpoint
}

// Authenticated reports whether the server requires a bearer token.
func (s *Server) Authenticated() bool { return s.opts.Token != "" }

// ServesChallenge reports whether a client on this machine can make this
// server prove that it knows the token (ChallengePath): it has a token, it
// listens on a loopback address and it is not set up to be reached
// through a proxy. The gateway records it in its status file, so that a
// listener that does not answer the challenge cannot pass for a gateway
// that never had one.
func (s *Server) ServesChallenge() bool {
	if s.ln == nil {
		return false
	}
	_, loopback, ok := CanonicalAddr(s.ln.Addr())
	return s.opts.Token != "" && len(s.opts.AllowedHosts) == 0 && ok && loopback
}

// SessionCount returns the number of open sessions.
func (s *Server) SessionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// CloseIfIdle refuses every new session from now on when no session is
// open, and reports whether it did. The check and the refusal are one
// step under the server's lock: an initialize either lands before it (and
// CloseIfIdle reports false) or is answered 503 from that instant, never
// accepted and then cut by the shutdown that follows. The caller then
// calls Shutdown.
func (s *Server) CloseIfIdle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sessions) > 0 {
		return false
	}
	s.closing = true
	return true
}

// Shutdown ends every session (canceling their requests and closing their
// streams), then stops the HTTP server, waiting at most until ctx ends.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	all := make([]*session, 0, len(s.sessions))
	for id, sess := range s.sessions {
		all = append(all, sess)
		delete(s.sessions, id)
	}
	s.mu.Unlock()
	for _, sess := range all {
		sess.shutdown()
	}
	s.stopOnce.Do(func() { close(s.stop) })
	var err error
	if s.httpSrv != nil {
		if err = s.httpSrv.Shutdown(ctx); err != nil {
			_ = s.httpSrv.Close()
		}
	}
	s.wg.Wait()
	return err
}

// sweep expires idle sessions until the server stops.
func (s *Server) sweep() {
	interval := min(s.opts.SessionIdleTimeout/4, time.Minute)
	interval = max(interval, 10*time.Millisecond)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case now := <-t.C:
			s.expireIdle(now)
		}
	}
}

// expireIdle ends the sessions idle for longer than SessionIdleTimeout.
func (s *Server) expireIdle(now time.Time) int {
	s.mu.Lock()
	var expired []*session
	for id, sess := range s.sessions {
		if sess.expired(now, s.opts.SessionIdleTimeout) {
			expired = append(expired, sess)
			delete(s.sessions, id)
		}
	}
	s.mu.Unlock()
	for _, sess := range expired {
		s.logger.Info("streamable HTTP session expired", "idle_timeout", s.opts.SessionIdleTimeout)
		sess.shutdown()
	}
	return len(expired)
}

// evictLeastRecentlyActive ends one session that is not in use (no request
// in flight, no GET stream open) to make room for a new one of principal.
// It reports false when every session is in use.
//
// Many clients never send DELETE: without this, their abandoned sessions
// would hold the cap until they expire and lock new clients out meanwhile.
// A client whose session is evicted gets 404 on its next request and, as
// the transport spec says, starts a new session.
//
// The victim is chosen so that a client opening sessions in a loop pays
// for it before anyone else does: a session of the same principal before
// one of another, then a session that did nothing since its initialize
// (what such a loop leaves behind) before one that was used, then the
// least recently active.
func (s *Server) evictLeastRecentlyActive(principal [32]byte) bool {
	s.mu.Lock()
	var victim *session
	var victimRank int
	var oldest time.Time
	for _, sess := range s.sessions {
		sess.mu.Lock()
		idle, last, used := sess.active == 0, sess.lastActive, sess.used
		sess.mu.Unlock()
		if !idle {
			continue
		}
		rank := 0
		if sess.principal != principal {
			rank += 2
		}
		if used {
			rank++
		}
		if victim == nil || rank < victimRank || (rank == victimRank && last.Before(oldest)) {
			victim, victimRank, oldest = sess, rank, last
		}
	}
	if victim != nil {
		delete(s.sessions, victim.id)
	}
	s.mu.Unlock()
	if victim == nil {
		return false
	}
	s.logger.Info("streamable HTTP session evicted to make room for a new one",
		"max_sessions", s.opts.MaxSessions, "idle_for", time.Since(oldest).Round(time.Second))
	victim.shutdown()
	return true
}

// errTooManySessions is returned when MaxSessions sessions are open and
// every one of them is in use.
var errTooManySessions = errors.New("too many open sessions")

// newSession opens a session for principal.
func (s *Server) newSession(principal [32]byte) (*session, error) {
	id, err := newSessionID()
	if err != nil {
		return nil, err
	}
	if !s.hasRoom() && s.expireIdle(time.Now()) == 0 && !s.evictLeastRecentlyActive(principal) {
		// Room is made from sessions not in use: the expired ones, else
		// the least recently active one.
		return nil, errTooManySessions
	}
	sess := &session{
		id:         id,
		principal:  principal,
		srv:        s,
		done:       make(chan struct{}),
		lastActive: time.Now(),
		progress:   make(map[string]*stream),
		sentOn:     make(map[string]*stream),
		inflight:   make(map[string]*inflight),
	}
	sess.cs, sess.closeCS = s.h.OpenSession(sess.notify)
	sess.cs.EnableContextRequests(sess.sendRequest)

	s.mu.Lock()
	switch {
	case s.closing:
		err = errors.New("server is shutting down")
	case len(s.sessions) >= s.opts.MaxSessions:
		err = errTooManySessions
	default:
		s.sessions[id] = sess
	}
	s.mu.Unlock()
	if err != nil {
		sess.shutdown()
		return nil, err
	}
	return sess, nil
}

func (s *Server) hasRoom() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions) < s.opts.MaxSessions
}

// lookup returns the open session id created by principal, or nil. A
// session of another principal is reported as unknown.
func (s *Server) lookup(id string, principal [32]byte) *session {
	if id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[id]
	if sess == nil || sess.principal != principal {
		return nil
	}
	return sess
}

// remove ends a session.
func (s *Server) remove(sess *session) {
	s.mu.Lock()
	if s.sessions[sess.id] == sess {
		delete(s.sessions, sess.id)
	}
	s.mu.Unlock()
	sess.shutdown()
}

// Proof is what a listener that knows token answers to a challenge: an
// HMAC-SHA256, keyed with the token, of a fixed context string, the
// address of the listener and the client's nonce. It shows knowledge of
// the token without disclosing it, and the nonce makes each answer
// single-use.
//
// addr is the canonical "ip:port" of the connection as each side sees it
// (CanonicalAddr): the local address of the accepted connection for the
// gateway, the remote address of its connection for the client. It binds
// the proof to the exact listener the client reached: another program,
// say on [::1]:8765 while the gateway is on 127.0.0.1:8765 or on another
// port, cannot obtain a valid answer by relaying the challenge to the
// gateway, which would sign its own address.
func Proof(token, addr string, nonce []byte) []byte {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(proofContext))
	mac.Write([]byte(addr))
	mac.Write([]byte{0})
	mac.Write(nonce)
	return mac.Sum(nil)
}

// CanonicalAddr returns the one spelling of a TCP address used in Proof:
// "ip:port" with the zone dropped and an IPv4-mapped IPv6 address written
// as IPv4. ok is false for anything that is not an IP address and port.
func CanonicalAddr(addr net.Addr) (canonical string, loopback, ok bool) {
	if addr == nil {
		return "", false, false
	}
	ap, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return "", false, false
	}
	ip := ap.Addr().WithZone("").Unmap()
	return netip.AddrPortFrom(ip, ap.Port()).String(), ip.IsLoopback(), true
}

// proofContext separates this use of the token from any other.
const proofContext = "leanproxy-mcp gateway listener proof v1\x00"

// principalOf fingerprints the credential of an authenticated request.
// Every client of a single-token server shares a principal; the binding
// still keeps a session from outliving a token change.
func (s *Server) principalOf(r *http.Request) [32]byte {
	if s.opts.Token == "" {
		return [32]byte{}
	}
	tok, _ := httpsec.BearerToken(r)
	return sha256.Sum256([]byte(tok))
}
