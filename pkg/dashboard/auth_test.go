package dashboard

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestRequireBearerTokenNoToken(t *testing.T) {
	called := false
	handler := requireBearerToken("", slog.Default())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.1:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if !called {
		t.Error("expected handler to be called when no token configured")
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
}

// TestRequireBearerTokenLoopbackNoLongerBypasses covers issue #316: when a
// token is configured, it is required from every client, loopback included.
// The previous version of requireBearerToken let any loopback process (a
// reverse proxy, or any other local user) skip the token entirely.
func TestRequireBearerTokenLoopbackNoLongerBypasses(t *testing.T) {
	handler := requireBearerToken("secret", slog.Default())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called for loopback without the token")
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401 for loopback without token", w.Code)
	}
}

func TestRequireBearerTokenLoopbackWithValidToken(t *testing.T) {
	called := false
	handler := requireBearerToken("secret", slog.Default())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if !called {
		t.Error("expected handler to be called for loopback with a valid token")
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
}

// A cookie never authenticates, whatever it holds: cookies are scoped to a
// host and not to a port, so every other local web service the browser
// visits receives them and could replay them here.
func TestRequireBearerTokenIgnoresCookies(t *testing.T) {
	sessions := newBrowserSessions()
	id, err := sessions.create()
	if err != nil {
		t.Fatal(err)
	}
	handler := requireBearerToken("secret", slog.Default(), sessions)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called for a cookie")
	}))
	for _, value := range []string{"secret", id, "wrong"} {
		for _, name := range []string{"leanproxy_dashboard_token", "session"} {
			req := httptest.NewRequest("GET", "/", nil)
			req.AddCookie(&http.Cookie{Name: name, Value: value})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("cookie %s=%s: status = %d, want 401", name, value, w.Code)
			}
		}
	}
}

// The token in the URL is not a way in any more: it would stay in the
// browser's history.
func TestRequireBearerTokenIgnoresQueryToken(t *testing.T) {
	handler := requireBearerToken("secret", slog.Default(), newBrowserSessions())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called for a token in the query string")
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/api/dashboard?token=secret", nil))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestRequireTokenRefusesSessions(t *testing.T) {
	sessions := newBrowserSessions()
	id, _ := sessions.create()
	reached := 0
	h := requireToken("secret", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
	for bearer, want := range map[string]int{"secret": http.StatusOK, id: http.StatusUnauthorized, "": http.StatusUnauthorized} {
		req := httptest.NewRequest("POST", "/login/code", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("bearer %q: status = %d, want %d", bearer, w.Code, want)
		}
	}
	if reached != 1 {
		t.Errorf("handler reached %d times, want once (the token only)", reached)
	}
	w := httptest.NewRecorder()
	requireToken("", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("no token: must not be reached") })).
		ServeHTTP(w, httptest.NewRequest("POST", "/login/code", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("no token configured: status = %d, want 404", w.Code)
	}
}

func TestAttemptLimiter(t *testing.T) {
	now := time.Unix(1000, 0)
	l := newAttemptLimiter(3, time.Minute)
	l.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if l.blockedFor("a") != 0 {
			t.Fatalf("blocked after %d failures, want after 3", i)
		}
		l.fail("a")
	}
	if got := l.blockedFor("a"); got != time.Minute {
		t.Fatalf("blockedFor = %s, want 1m", got)
	}
	if l.blockedFor("b") != 0 {
		t.Fatal("another address must not be blocked")
	}
	now = now.Add(61 * time.Second)
	if l.blockedFor("a") != 0 {
		t.Fatal("still blocked after the window")
	}
	// Bounded memory: addresses beyond the table share one window.
	for i := 0; i < loginLimiterKeys+50; i++ {
		l.fail(strconv.Itoa(i))
	}
	if n := len(l.windows); n > loginLimiterKeys+1 {
		t.Fatalf("limiter tracks %d keys, want at most %d", n, loginLimiterKeys+1)
	}
	if l.blockedFor("never-seen") == 0 {
		t.Fatal("the shared overflow window must block once it is full of failures")
	}
}

func TestRequireBearerTokenMissingAuth(t *testing.T) {
	handler := requireBearerToken("secret", slog.Default())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called without auth")
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.1:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestRequireBearerTokenWrongAuth(t *testing.T) {
	handler := requireBearerToken("secret", slog.Default())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called with wrong token")
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer wrongtoken")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestRequireBearerTokenValidAuth(t *testing.T) {
	called := false
	handler := requireBearerToken("secret", slog.Default())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if !called {
		t.Error("expected handler to be called with valid token")
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
}

func TestRequireBearerTokenInvalidAuthScheme(t *testing.T) {
	handler := requireBearerToken("secret", slog.Default())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("handler should not be called with invalid scheme")
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.1:12345"
	req.Header.Set("Authorization", "Basic secret")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestIsLoopbackLocalhostHost(t *testing.T) {
	req := httptest.NewRequest("GET", "http://localhost:9090/", nil)
	req.RemoteAddr = "10.0.0.1:12345"
	if isLoopback(req) {
		t.Error("expected non-loopback remote addr to NOT be loopback even with Host header")
	}
}

func TestIsLoopbackRemoteAddr(t *testing.T) {
	req := httptest.NewRequest("GET", "http://example.com:9090/", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	if !isLoopback(req) {
		t.Error("expected 127.0.0.1 remote addr to be loopback")
	}
}

func TestIsLoopbackNonLoopback(t *testing.T) {
	req := httptest.NewRequest("GET", "http://example.com:9090/", nil)
	req.RemoteAddr = "10.0.0.1:12345"
	if isLoopback(req) {
		t.Error("expected 10.0.0.1 to NOT be loopback")
	}
}

func TestIsLoopbackIPv6LoopbackRemoteAddr(t *testing.T) {
	req := httptest.NewRequest("GET", "http://example.com:9090/", nil)
	req.RemoteAddr = "[::1]:12345"
	if !isLoopback(req) {
		t.Error("expected ::1 remote addr to be loopback")
	}
}
