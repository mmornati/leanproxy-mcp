package dashboard

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/metrics"
)

const flowToken = "a-long-lived-dashboard-token"

// startDashboard runs the real dashboard (ListenAndServe: Host checks,
// security headers, auth) on an ephemeral loopback port.
func startDashboard(t *testing.T, cfg Config) string {
	t.Helper()
	cfg.Bind = "127.0.0.1:0"
	srv, err := ListenAndServe(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	if !waitForServer(srv.Addr) {
		t.Fatal("server did not start within timeout")
	}
	return "http://" + srv.Addr
}

type flowResponse struct {
	status  int
	body    string
	header  http.Header
	cookies []*http.Cookie
}

// call sends one request; bearer, when not empty, is the Authorization
// bearer. client may be nil.
func call(t *testing.T, client *http.Client, method, target, bearer string, form url.Values, headers map[string]string) flowResponse {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return flowResponse{status: resp.StatusCode, body: string(data), header: resp.Header, cookies: resp.Cookies()}
}

// secretAdmin is sampleAdmin with values that must never reach a page
// served without authentication.
func secretAdmin() *fakeAdmin {
	admin := sampleAdmin()
	admin.servers = append(admin.servers, ServerStatus{Name: "private-srv", Transport: "stdio", Enabled: true, State: "idle", Health: HealthOK, Summary: "Up"})
	return admin
}

// shellLeaks are the fixture's data: none may appear in a public page.
var shellLeaks = []string{"4242", "/cfg.yaml", "garmin", "Authentication refused", "private-srv", "claude-code", "get_activities", "server-1", "tool-a", "6.0K", "20.0K", "chars/4", flowToken}

// The whole browser sign-in, as the page's scripts drive it: a one-time
// code minted with the token, the public sign-in page, the exchange for a
// session id, data requests with that id as a bearer, sign-out.
func TestBrowserSignInFlow(t *testing.T) {
	sum := fixtureSummary()
	admin := secretAdmin()
	base := startDashboard(t, Config{Token: flowToken, Admin: admin, Usage: fixtureServerUsage(sum)})
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	// browser keeps whatever cookie the dashboard would set and sends it
	// back, as a browser does.
	browser := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// 1. `daemon open` mints a code with the token.
	if r := call(t, nil, "POST", base+"/login/code", "", nil, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("minting a code without the token = %d, want 401", r.status)
	}
	minted := call(t, nil, "POST", base+"/login/code", flowToken, nil, nil)
	code := strings.TrimSpace(minted.body)
	if minted.status != http.StatusOK || len(code) < 32 {
		t.Fatalf("mint = %d %q", minted.status, code)
	}

	// 2. The browser opens /login?code=...: a static page, no cookie, no
	// secret, and the code is not spent by the GET (a prefetch is
	// harmless).
	for i := 0; i < 2; i++ {
		page := call(t, browser, "GET", base+"/login?code="+code, "", nil, map[string]string{"Accept": "text/html"})
		if page.status != http.StatusOK || !strings.Contains(page.body, `src="/static/login.js"`) {
			t.Fatalf("login page = %d %s", page.status, page.body)
		}
		if strings.Contains(page.body, code) || strings.Contains(page.body, flowToken) || len(page.cookies) != 0 {
			t.Fatalf("the login page echoes a secret or sets a cookie: %s %v", page.body, page.cookies)
		}
		if strings.Contains(page.body, "<script>") || strings.Contains(page.body, "<style") {
			t.Fatal("the login page has an inline script or style, which the CSP refuses")
		}
	}
	for _, asset := range []string{"/static/login.js", "/static/app.js", "/static/htmx.min.js", "/static/app.css"} {
		if r := call(t, browser, "GET", base+asset, "", nil, nil); r.status != http.StatusOK {
			t.Fatalf("%s without credentials = %d, want 200 (the pages need it before signing in)", asset, r.status)
		}
	}

	// 3. login.js exchanges the code, in a POST body, for a session id.
	exchanged := call(t, browser, "POST", base+"/login/session", "", url.Values{"code": {code}}, map[string]string{"Origin": base})
	session := strings.TrimSpace(exchanged.body)
	if exchanged.status != http.StatusOK || len(session) < 32 || session == flowToken || session == code {
		t.Fatalf("exchange = %d %q", exchanged.status, session)
	}
	if len(exchanged.cookies) != 0 || len(jar.Cookies(mustURL(t, base))) != 0 {
		t.Fatalf("the dashboard set a cookie: %v", exchanged.cookies)
	}
	if again := call(t, browser, "POST", base+"/login/session", "", url.Values{"code": {code}}, nil); again.status != http.StatusUnauthorized {
		t.Fatalf("second use of the code = %d, want 401", again.status)
	}

	// 4. The shell is public and holds no data; the fragments need the
	// session and carry it.
	shell := call(t, browser, "GET", base+"/", "", nil, nil)
	if shell.status != http.StatusOK || !strings.Contains(shell.body, `data-auth="required"`) || !strings.Contains(shell.body, `id="sign-out"`) {
		t.Fatalf("shell = %d %s", shell.status, shell.body)
	}
	for _, leak := range shellLeaks {
		if strings.Contains(shell.body, leak) {
			t.Errorf("the unauthenticated shell contains %q", leak)
		}
	}
	fragments := map[string]string{
		"/admin/overview":           "pid 4242",
		"/admin/servers":            "private-srv",
		"/admin/sessions":           "claude-code",
		"/admin/calls":              "get_activities",
		"/api/dashboard":            "6.0K",
		"/api/dashboard/meta":       "2 servers today",
		"/api/dashboard/servers":    "server-1",
		"/api/dashboard/tool-pins":  "",
		"/api/dashboard/json":       "server-1",
		"/api/admin/servers":        "private-srv",
		"/api/dashboard/servers/x":  "Server: x",
		"/api/admin/calls?limit=10": "get_activities",
	}
	for path, want := range fragments {
		if r := call(t, browser, "GET", base+path, "", nil, nil); r.status != http.StatusUnauthorized {
			t.Errorf("%s without a session = %d, want 401", path, r.status)
		}
		r := call(t, browser, "GET", base+path, session, nil, nil)
		if r.status != http.StatusOK || !strings.Contains(r.body, want) {
			t.Errorf("%s with the session = %d, want 200 with %q: %s", path, r.status, want, r.body)
		}
		if r := call(t, nil, "GET", base+path, flowToken, nil, nil); r.status != http.StatusOK {
			t.Errorf("%s with the token = %d, want 200", path, r.status)
		}
	}

	// 5. The session id is a bearer and nothing else: as a cookie (what
	// another local web service would replay) it opens nothing, reads or
	// writes.
	for _, name := range []string{"leanproxy_dashboard_token", "session"} {
		cookie := map[string]string{"Cookie": name + "=" + session, "X-LeanProxy-Admin": "1"}
		if r := call(t, nil, "GET", base+"/admin/servers", "", nil, cookie); r.status != http.StatusUnauthorized {
			t.Errorf("session id as cookie %s: GET = %d, want 401", name, r.status)
		}
		if r := call(t, nil, "POST", base+"/admin/servers", "", url.Values{"name": {"evil"}, "transport": {"stdio"}, "command": {"/bin/sh"}}, cookie); r.status != http.StatusUnauthorized {
			t.Errorf("session id as cookie %s: POST /admin/servers = %d, want 401", name, r.status)
		}
		if r := call(t, nil, "POST", base+"/login/code", "", nil, cookie); r.status != http.StatusUnauthorized {
			t.Errorf("session id as cookie %s: POST /login/code = %d, want 401", name, r.status)
		}
	}
	if len(admin.added) != 0 {
		t.Fatalf("a cookie added a server: %v", admin.added)
	}
	// A session cannot mint sign-in codes: it would renew itself forever.
	if r := call(t, browser, "POST", base+"/login/code", session, nil, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("minting a code with a session = %d, want 401", r.status)
	}
	// The token in the URL is not accepted any more.
	if r := call(t, nil, "GET", base+"/login?token="+flowToken, "", nil, nil); len(r.cookies) != 0 || strings.Contains(r.body, "logged in") {
		t.Fatalf("GET /login?token= still signs in: %d %s", r.status, r.body)
	}
	if r := call(t, nil, "GET", base+"/admin/servers?token="+flowToken, "", nil, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("token in the query string = %d, want 401", r.status)
	}

	// 6. Writes work with the session, the admin header and the page's
	// own Origin; a foreign Origin is refused.
	form := url.Values{"name": {"added"}, "transport": {"stdio"}, "command": {"true"}}
	if r := call(t, browser, "POST", base+"/admin/servers", session, form, map[string]string{"X-LeanProxy-Admin": "1", "Origin": "http://evil.example"}); r.status != http.StatusForbidden {
		t.Fatalf("cross-origin write = %d, want 403", r.status)
	}
	if r := call(t, browser, "POST", base+"/admin/servers", session, form, map[string]string{"Origin": base}); r.status != http.StatusForbidden {
		t.Fatalf("write without the admin header = %d, want 403", r.status)
	}
	if r := call(t, browser, "POST", base+"/admin/servers", session, form, map[string]string{"X-LeanProxy-Admin": "1", "Origin": base}); r.status != http.StatusOK || !strings.Contains(r.body, "added added.") {
		t.Fatalf("write with the session = %d %s", r.status, r.body)
	}

	// 7. Sign-out ends the session in the proxy; the token is untouched.
	if r := call(t, browser, "POST", base+"/logout", session, nil, map[string]string{"Origin": base}); r.status != http.StatusNoContent {
		t.Fatalf("logout = %d, want 204", r.status)
	}
	if r := call(t, browser, "GET", base+"/admin/servers", session, nil, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("after logout the session still works: %d", r.status)
	}
	if r := call(t, nil, "POST", base+"/logout", flowToken, nil, nil); r.status != http.StatusNoContent {
		t.Fatalf("logout with the token = %d, want 204", r.status)
	}
	if r := call(t, nil, "GET", base+"/admin/servers", flowToken, nil, nil); r.status != http.StatusOK {
		t.Fatalf("the token stopped working after a logout: %d", r.status)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// A browser session ends by itself after browserSessionTTL.
func TestBrowserSessionExpires(t *testing.T) {
	s := newServer(Config{Token: flowToken, Admin: sampleAdmin()})
	globalLogger = slog.New(slog.DiscardHandler)
	sessions := newBrowserSessions()
	h := requireBearerToken(flowToken, globalLogger, sessions)(s.routes())
	id, err := sessions.create()
	if err != nil {
		t.Fatal(err)
	}
	sessions.mu.Lock()
	left := time.Until(sessions.ids[id])
	sessions.mu.Unlock()
	if left > browserSessionTTL || left < browserSessionTTL-time.Minute {
		t.Fatalf("a new session lasts %s, want %s", left, browserSessionTTL)
	}
	bearer := map[string]string{"Authorization": "Bearer " + id}
	if rec := doRequest(h, "GET", "/admin/servers", nil, bearer); rec.Code != http.StatusOK {
		t.Fatalf("live session = %d, want 200", rec.Code)
	}
	sessions.mu.Lock()
	sessions.ids[id] = time.Now().Add(-time.Second)
	sessions.mu.Unlock()
	if rec := doRequest(h, "GET", "/admin/servers", nil, bearer); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired session = %d, want 401", rec.Code)
	}
	sessions.mu.Lock()
	_, kept := sessions.ids[id]
	sessions.mu.Unlock()
	if kept {
		t.Fatal("an expired session must be forgotten")
	}
}

// Wrong codes are throttled: after loginMaxFailures the endpoint answers
// 429 with Retry-After, even to a valid code, until the window ends.
func TestLoginSessionThrottlesFailures(t *testing.T) {
	base := startDashboard(t, Config{Token: flowToken})
	for i := 0; i < loginMaxFailures; i++ {
		if r := call(t, nil, "POST", base+"/login/session", "", url.Values{"code": {"wrong"}}, nil); r.status != http.StatusUnauthorized {
			t.Fatalf("wrong code %d = %d, want 401", i, r.status)
		}
	}
	code := strings.TrimSpace(call(t, nil, "POST", base+"/login/code", flowToken, nil, nil).body)
	r := call(t, nil, "POST", base+"/login/session", "", url.Values{"code": {code}}, nil)
	if r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") == "" {
		t.Fatalf("after %d failures = %d (Retry-After %q), want 429", loginMaxFailures, r.status, r.header.Get("Retry-After"))
	}
	// The token itself is not throttled: the API and the CLI keep working.
	if r := call(t, nil, "GET", base+"/api/dashboard", flowToken, nil, nil); r.status != http.StatusOK {
		t.Fatalf("token request while sign-in is throttled = %d, want 200", r.status)
	}
}

// A successful exchange is not counted, and the limiter lets sign-in
// through again once its window has passed.
func TestLoginSessionThrottleRecovers(t *testing.T) {
	codes, sessions := newLoginCodes(), newBrowserSessions()
	now := time.Now()
	limiter := newAttemptLimiter(2, time.Minute)
	limiter.now = func() time.Time { return now }
	h := handleLoginSession(codes, sessions, limiter)
	post := func(code string) int {
		return doRequest(h, "POST", "/login/session", url.Values{"code": {code}}, nil).Code
	}
	for i := 0; i < 5; i++ {
		code, _ := codes.mint()
		if got := post(code); got != http.StatusOK {
			t.Fatalf("valid sign-in %d = %d, want 200", i, got)
		}
	}
	post("bad")
	post("bad")
	code, _ := codes.mint()
	if got := post(code); got != http.StatusTooManyRequests {
		t.Fatalf("throttled = %d, want 429", got)
	}
	now = now.Add(2 * time.Minute)
	if got := post(code); got != http.StatusOK {
		t.Fatalf("after the window = %d, want 200 (a refused attempt must not spend the code)", got)
	}
}

// Without a token the dashboard is read-only and needs no sign-in: the
// shell says so, the fragments answer, and the sign-in endpoints do not
// exist.
func TestReadOnlyDashboardNeedsNoSignIn(t *testing.T) {
	admin := secretAdmin()
	base := startDashboard(t, Config{Admin: admin, Usage: fixtureServerUsage(fixtureSummary())})
	shell := call(t, nil, "GET", base+"/", "", nil, nil)
	if shell.status != http.StatusOK || !strings.Contains(shell.body, `data-auth="none"`) || !strings.Contains(shell.body, "Read-only") {
		t.Fatalf("shell = %d %s", shell.status, shell.body)
	}
	if strings.Contains(shell.body, `id="sign-out"`) || strings.Contains(shell.body, "Add a server") {
		t.Fatal("a read-only shell offers sign-out or the add-server form")
	}
	for _, leak := range shellLeaks {
		if strings.Contains(shell.body, leak) {
			t.Errorf("the shell contains %q", leak)
		}
	}
	for path, want := range map[string]string{"/admin/servers": "private-srv", "/admin/overview": "pid 4242", "/api/dashboard": "6.0K", "/static/app.js": "sessionStorage"} {
		if r := call(t, nil, "GET", base+path, "", nil, nil); r.status != http.StatusOK || !strings.Contains(r.body, want) {
			t.Errorf("%s = %d, want 200 with %q", path, r.status, want)
		}
	}
	for _, req := range [][2]string{{"GET", "/login"}, {"POST", "/login/code"}, {"POST", "/login/session"}, {"POST", "/logout"}} {
		if r := call(t, nil, req[0], base+req[1], "", nil, nil); r.status != http.StatusNotFound && r.status != http.StatusMethodNotAllowed {
			t.Errorf("%s %s on a token-less dashboard = %d, want 404 or 405", req[0], req[1], r.status)
		}
	}
	if r := call(t, nil, "POST", base+"/admin/servers", "", url.Values{"name": {"x"}}, map[string]string{"X-LeanProxy-Admin": "1"}); r.status != http.StatusForbidden {
		t.Fatalf("write on a read-only dashboard = %d, want 403", r.status)
	}
}

// The scripts do what the server relies on: the session is kept in
// sessionStorage and sent as a bearer, never put in a cookie.
func TestScriptsUseSessionStorageAndBearer(t *testing.T) {
	app, err := assetsFS.ReadFile("assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	login, err := assetsFS.ReadFile("assets/login.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"sessionStorage", "htmx:configRequest", `"Bearer " + s`, "/logout", "status === 401"} {
		if !strings.Contains(string(app), want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
	for _, want := range []string{"sessionStorage.setItem", "/login/session", "replaceState", `window.location.replace("/")`} {
		if !strings.Contains(string(login), want) {
			t.Errorf("login.js lacks %q", want)
		}
	}
	for _, js := range []string{string(app), string(login)} {
		if strings.Contains(js, "document.cookie") || strings.Contains(js, "localStorage") {
			t.Error("a script uses a cookie or localStorage for the session")
		}
	}
}

func fixtureServerUsage(sum *metrics.UsageSummary) func() *metrics.UsageSummary {
	return func() *metrics.UsageSummary { return sum }
}
