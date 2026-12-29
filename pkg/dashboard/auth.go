package dashboard

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/httpsec"
)

// How a browser signs in (the dashboard has a token):
//
//  1. `leanproxy-mcp daemon open` asks POST /login/code, with the token,
//     for a one-time code and opens /login?code=<code>.
//  2. GET /login serves a static page; its script (static/login.js) takes
//     the code out of the address bar and POSTs it to /login/session.
//  3. /login/session redeems the code for a random session id, which the
//     script keeps in sessionStorage and the dashboard's script sends as
//     "Authorization: Bearer <id>" with every request.
//
// There is no cookie. A cookie is scoped to a host, not to a port: every
// other web service on 127.0.0.1 the browser visits would receive it and
// could replay it against the dashboard. sessionStorage belongs to the
// dashboard's own origin (scheme, host and port) and to one tab.

// requireBearerToken returns middleware enforcing token, if any, on every
// request. No token: everything is allowed (a non-loopback bind without a
// token is refused at startup by ListenAndServe).
//
// A configured token is required from every client, loopback included
// (issue #316). The request must carry "Authorization: Bearer <value>",
// where value is the token itself or, with a session store, the id of a
// live browser session. Nothing else is looked at: no cookie, no query
// parameter.
func requireBearerToken(token string, logger *slog.Logger, sessions ...*browserSessions) func(http.Handler) http.Handler {
	store := firstSessions(sessions)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if token == "" {
				next.ServeHTTP(w, r)
				return
			}
			if provided, ok := httpsec.BearerToken(r); ok {
				if subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1 || store.valid(provided) {
					next.ServeHTTP(w, r)
					return
				}
			}
			unauthorized(w)
		})
	}
}

// requireToken is requireBearerToken without the browser sessions: only
// the token itself passes. It guards what a browser session must not be
// able to do, such as minting sign-in codes (a stolen session would
// otherwise renew itself forever).
func requireToken(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" {
			http.Error(w, "dashboard token authentication is not configured", http.StatusNotFound)
			return
		}
		if !httpsec.ValidBearer(r, token) {
			unauthorized(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer realm=%q", "dashboard"))
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
}

func isLoopback(r *http.Request) bool {
	remoteAddr := r.RemoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		remoteAddr = h
	}
	if remoteAddr == "localhost" || remoteAddr == "127.0.0.1" || remoteAddr == "::1" {
		return true
	}
	remoteIP := net.ParseIP(remoteAddr)
	if remoteIP != nil && remoteIP.IsLoopback() {
		return true
	}

	return false
}

// handleLoginPage serves the sign-in page: static HTML with no data and
// no secret. It does not look at the code in the URL, so a link preview or
// a prefetch of the address cannot spend it; only the page's script does,
// with a POST.
func (s *server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if !s.authRequired {
		http.Error(w, "dashboard token authentication is not configured", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, "login", nil)
}

// maxLoginFormBytes bounds the body of POST /login/session.
const maxLoginFormBytes = 4 << 10

// handleLoginSession redeems a one-time code (form field "code", never the
// query string) for a browser session id, answered as plain text. Wrong
// codes are throttled per client address.
func handleLoginSession(codes *loginCodes, sessions *browserSessions, limiter *attemptLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		key := remoteHost(r)
		if wait := limiter.blockedFor(key); wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			http.Error(w, "Too many failed sign-in attempts, try again later", http.StatusTooManyRequests)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxLoginFormBytes)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		if !codes.redeem(r.PostFormValue("code")) {
			limiter.fail(key)
			unauthorized(w)
			return
		}
		id, err := sessions.create()
		if err != nil {
			http.Error(w, "cannot create a session", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(id))
	}
}

// handleLogout ends the browser session named by the Authorization header.
// It answers 204 whether or not there was one: there is nothing to learn
// from it. The long-lived token is not a session and is left alone.
func handleLogout(sessions *browserSessions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if id, ok := httpsec.BearerToken(r); ok {
			sessions.drop(id)
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	}
}

func remoteHost(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// Failed sign-in throttling: after loginMaxFailures wrong codes within
// loginFailureWindow, a client address is refused until the window ends.
// A code is 192 random bits, so this is not what makes guessing
// infeasible; it keeps a local process from hammering the endpoint.
const (
	loginMaxFailures   = 10
	loginFailureWindow = time.Minute
	// loginLimiterKeys bounds the addresses tracked at once.
	loginLimiterKeys = 1024
)

type attemptWindow struct {
	start    time.Time
	failures int
}

// attemptLimiter counts failures per key over a fixed window, in bounded
// memory.
type attemptLimiter struct {
	max    int
	window time.Duration
	now    func() time.Time

	mu      sync.Mutex
	windows map[string]*attemptWindow
}

func newAttemptLimiter(max int, window time.Duration) *attemptLimiter {
	return &attemptLimiter{max: max, window: window, now: time.Now, windows: make(map[string]*attemptWindow)}
}

// overflowKey is the window shared by the addresses that did not fit in
// the table.
const overflowKey = ""

// liveLocked returns key's window when it has not ended yet.
func (l *attemptLimiter) liveLocked(key string, now time.Time) *attemptWindow {
	w := l.windows[key]
	if w == nil {
		return nil
	}
	if !now.Before(w.start.Add(l.window)) {
		delete(l.windows, key)
		return nil
	}
	return w
}

// blockedFor returns how long key is still refused, or 0.
func (l *attemptLimiter) blockedFor(key string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for _, k := range []string{key, overflowKey} {
		if w := l.liveLocked(k, now); w != nil && w.failures >= l.max {
			return w.start.Add(l.window).Sub(now)
		}
	}
	return 0
}

// fail records one failure of key.
func (l *attemptLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if w := l.liveLocked(key, now); w != nil {
		w.failures++
		return
	}
	if len(l.windows) >= loginLimiterKeys {
		for k := range l.windows {
			l.liveLocked(k, now)
		}
	}
	if len(l.windows) >= loginLimiterKeys {
		// Too many addresses at once: the new ones share a window rather
		// than grow the table.
		key = overflowKey
		if w := l.liveLocked(key, now); w != nil {
			w.failures++
			return
		}
	}
	l.windows[key] = &attemptWindow{start: now, failures: 1}
}

// loginCodeTTL is how long a one-time sign-in code can be redeemed.
const loginCodeTTL = time.Minute

// loginCodes are one-time sign-in codes: each is random, valid for
// loginCodeTTL and redeemable once.
type loginCodes struct {
	mu    sync.Mutex
	codes map[string]time.Time
}

func newLoginCodes() *loginCodes {
	return &loginCodes{codes: make(map[string]time.Time)}
}

// mint returns a new code.
func (l *loginCodes) mint() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	code := hex.EncodeToString(b[:])
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for c, exp := range l.codes {
		if now.After(exp) {
			delete(l.codes, c)
		}
	}
	l.codes[code] = now.Add(loginCodeTTL)
	return code, nil
}

// redeem consumes code and reports whether it was valid.
func (l *loginCodes) redeem(code string) bool {
	if l == nil || code == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	exp, ok := l.codes[code]
	delete(l.codes, code)
	return ok && time.Now().Before(exp)
}

// handleLoginCode answers with a new one-time sign-in code, as plain text.
// It is mounted behind requireToken.
func handleLoginCode(codes *loginCodes) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		code, err := codes.mint()
		if err != nil {
			http.Error(w, "cannot create a sign-in code", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(code))
	}
}

// browserSessionTTL is how long a browser stays signed in.
const browserSessionTTL = 12 * time.Hour

// browserSessions are the signed-in browsers: random ids kept in memory,
// each valid for browserSessionTTL. A proxy restart signs everyone out.
type browserSessions struct {
	mu  sync.Mutex
	ids map[string]time.Time
}

func newBrowserSessions() *browserSessions {
	return &browserSessions{ids: make(map[string]time.Time)}
}

func firstSessions(s []*browserSessions) *browserSessions {
	if len(s) == 0 {
		return nil
	}
	return s[0]
}

func (b *browserSessions) create() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw[:])
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, exp := range b.ids {
		if now.After(exp) {
			delete(b.ids, k)
		}
	}
	b.ids[id] = now.Add(browserSessionTTL)
	return id, nil
}

func (b *browserSessions) valid(id string) bool {
	if b == nil || id == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	exp, ok := b.ids[id]
	if ok && time.Now().After(exp) {
		delete(b.ids, id)
		return false
	}
	return ok
}

// drop ends a session.
func (b *browserSessions) drop(id string) {
	if b == nil || id == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.ids, id)
}
