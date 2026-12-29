package streamhttp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
)

const rawInit = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

func (ts *testServer) challenge(t *testing.T, method, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+ts.srv.Addr()+ChallengePath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// The listener proves it knows the token, to a client that sends none.
func TestChallengeProvesKnowledgeOfTheToken(t *testing.T) {
	ts := startServer(t, nil)
	nonce := make([]byte, ChallengeNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	body := `{"nonce":"` + base64.RawURLEncoding.EncodeToString(nonce) + `"}`
	resp := ts.challenge(t, http.MethodPost, body, nil)
	out := expectStatus(t, resp, http.StatusOK)
	var answer struct {
		Proof string `json:"proof"`
	}
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatal(err)
	}
	got, _ := hex.DecodeString(answer.Proof)
	addr := ts.srv.Addr() // 127.0.0.1:<port>, already canonical
	_, port, _ := net.SplitHostPort(addr)
	if !hmac.Equal(got, Proof(testToken, addr, nonce)) {
		t.Fatalf("proof %q is not the HMAC of the address and nonce under the token", answer.Proof)
	}
	// A relay on another address or port of this machine would need the
	// proof for its own address.
	for _, other := range []string{"[::1]:" + port, "127.0.0.1:1", "127.0.0.2:" + port} {
		if hmac.Equal(got, Proof(testToken, other, nonce)) {
			t.Fatalf("the proof for %s is also valid for %s", addr, other)
		}
	}
	if hmac.Equal(got, Proof("another-token-0123456789", addr, nonce)) {
		t.Fatal("the proof does not depend on the token")
	}
	if strings.Contains(out, testToken) {
		t.Fatal("the answer discloses the token")
	}

	expectStatus(t, ts.challenge(t, http.MethodGet, "", nil), http.StatusMethodNotAllowed)
	expectStatus(t, ts.challenge(t, http.MethodPost, `{"nonce":"c2hvcnQ"}`, nil), http.StatusBadRequest)
	expectStatus(t, ts.challenge(t, http.MethodPost, `not json`, nil), http.StatusBadRequest)
	// The Host and Origin checks still apply.
	expectStatus(t, ts.challenge(t, http.MethodPost, body, map[string]string{"Host": "evil.example"}), http.StatusForbidden)
	expectStatus(t, ts.challenge(t, http.MethodPost, body, map[string]string{"Origin": "https://evil.example"}), http.StatusForbidden)
	// And the MCP endpoint still needs the token.
	expectStatus(t, ts.request(http.MethodPost, "", rawInit, map[string]string{"Authorization": ""}), http.StatusUnauthorized)

	// A gateway without a token has nothing to prove.
	open := startServer(t, func(o *Options) { o.Token = "" })
	expectStatus(t, open.challenge(t, http.MethodPost, body, nil), http.StatusNotFound)
}

func TestCanonicalAddr(t *testing.T) {
	for in, want := range map[string]string{
		"127.0.0.1:8765":          "127.0.0.1:8765 true",
		"[::1]:8765":              "[::1]:8765 true",
		"[::ffff:127.0.0.1]:8765": "127.0.0.1:8765 true",
		"[fe80::1%lo0]:80":        "[fe80::1]:80 false",
		"192.168.1.5:80":          "192.168.1.5:80 false",
	} {
		ap, err := net.ResolveTCPAddr("tcp", in)
		if err != nil {
			t.Fatal(err)
		}
		got, loopback, ok := CanonicalAddr(ap)
		if !ok || fmt.Sprintf("%s %v", got, loopback) != want {
			t.Errorf("CanonicalAddr(%s) = %q %v %v, want %s", in, got, loopback, ok, want)
		}
	}
	if _, _, ok := CanonicalAddr(nil); ok {
		t.Error("nil address accepted")
	}
	if _, _, ok := CanonicalAddr(&net.UnixAddr{Name: "/tmp/x", Net: "unix"}); ok {
		t.Error("a unix address accepted")
	}
}

// The challenge is an answer derived from the token: it is given to a
// local peer on a loopback listener only.
func TestChallengeIsLoopbackOnly(t *testing.T) {
	ts := startServer(t, nil)
	body := `{"nonce":"` + base64.RawURLEncoding.EncodeToString(make([]byte, ChallengeNonceBytes)) + `"}`
	_, port, _ := net.SplitHostPort(ts.srv.Addr())
	callWith := func(remote string, local net.Addr, host string, hdr map[string]string) int {
		req := httptest.NewRequest(http.MethodPost, ChallengePath, strings.NewReader(body))
		req.RemoteAddr = remote
		req.Host = host
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		if local != nil {
			req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, local))
		}
		rec := httptest.NewRecorder()
		ts.srv.handleChallenge(rec, req)
		return rec.Code
	}
	call := func(remote string, local net.Addr) int {
		return callWith(remote, local, "127.0.0.1:"+port, nil)
	}
	lo := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8765}
	lan := &net.TCPAddr{IP: net.IPv4(192, 168, 1, 5), Port: 8765}
	for _, tc := range []struct {
		remote string
		local  net.Addr
		want   int
	}{
		{"127.0.0.1:50000", lo, http.StatusOK},
		{"[::1]:50000", &net.TCPAddr{IP: net.IPv6loopback, Port: 8765}, http.StatusOK},
		{"192.168.1.9:50000", lo, http.StatusNotFound},
		{"127.0.0.1:50000", lan, http.StatusNotFound},
		{"192.168.1.9:50000", lan, http.StatusNotFound},
		{"127.0.0.1:50000", nil, http.StatusNotFound},
		{"not-an-address", lo, http.StatusNotFound},
	} {
		if got := call(tc.remote, tc.local); got != tc.want {
			t.Errorf("peer %s, local %v: status %d, want %d", tc.remote, tc.local, got, tc.want)
		}
	}
}

// A reverse proxy on this machine makes every client look local: its marks
// and a Host that is not this listener's loopback address give 404.
func TestChallengeIsNotServedThroughAProxy(t *testing.T) {
	ts := startServer(t, nil)
	_, port, _ := net.SplitHostPort(ts.srv.Addr())
	body := `{"nonce":"` + base64.RawURLEncoding.EncodeToString(make([]byte, ChallengeNonceBytes)) + `"}`
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP", "Via"} {
		expectStatus(t, ts.challenge(t, http.MethodPost, body, map[string]string{name: "x"}), http.StatusNotFound)
	}
	expectStatus(t, ts.challenge(t, http.MethodPost, body, map[string]string{"Host": "localhost:" + port}), http.StatusOK)
	expectStatus(t, ts.challenge(t, http.MethodPost, body, map[string]string{"Host": "[::1]:" + port}), http.StatusOK)
	expectStatus(t, ts.challenge(t, http.MethodPost, body, nil), http.StatusOK)
	// A Host that passes the Host check without being a loopback name
	// with the listener's port.
	for _, host := range []string{"mcp.example.com:" + port, "localhost:1", "localhost"} {
		req := httptest.NewRequest(http.MethodPost, ChallengePath, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:50000"
		req.Host = host
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, net.Addr(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8765})))
		rec := httptest.NewRecorder()
		ts.srv.handleChallenge(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("Host %q: status %d, want 404", host, rec.Code)
		}
	}
}

// With extra allowed hosts the gateway is set up to be reached through
// something else: no challenge at all.
func TestChallengeIsOffWithAllowedHosts(t *testing.T) {
	ts := startServer(t, func(o *Options) { o.AllowedHosts = []string{"mcp.example.com"} })
	body := `{"nonce":"` + base64.RawURLEncoding.EncodeToString(make([]byte, ChallengeNonceBytes)) + `"}`
	expectStatus(t, ts.challenge(t, http.MethodPost, body, nil), http.StatusNotFound)
	if ts.srv.ServesChallenge() {
		t.Fatal("ServesChallenge is true with allowed hosts")
	}
	if with := startServer(t, nil); !with.srv.ServesChallenge() {
		t.Fatal("ServesChallenge is false for a loopback server with a token")
	}
	if open := startServer(t, func(o *Options) { o.Token = "" }); open.srv.ServesChallenge() {
		t.Fatal("ServesChallenge is true without a token")
	}
}

// A request sent without an id is not run as a notification.
func TestIDLessRequestIsNotRun(t *testing.T) {
	ts := startServer(t, nil)
	sid := ts.initialize("2025-11-25", `{}`)
	before := ts.h.n.Load()
	expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"invoke_tool","arguments":{"server":"docs","tool":"echo"}}}`, nil), http.StatusAccepted)
	if got := ts.h.n.Load(); got != before {
		t.Fatalf("the handler ran %d time(s) for a request without id", got-before)
	}
	if ts.up.calls.Load() != 0 {
		t.Fatal("a tool was called by a message without id")
	}
	// A real notification still reaches the handler.
	expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`, nil), http.StatusAccepted)
	if got := ts.h.n.Load(); got != before+1 {
		t.Fatalf("a notification reached the handler %d time(s), want 1", got-before)
	}
}

// Only so many requests wait for a slot; answers and cancellations are
// never refused for it.
func TestWaitingRequestsAreCapped(t *testing.T) {
	ts := startServer(t, func(o *Options) { o.MaxConcurrent = 1 })
	sid := ts.initialize("2025-11-25", `{}`)
	hang := func(id int) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"invoke_tool","arguments":{"server":"docs","tool":"hang"}}}`, id)
	}
	limit := 1 + queueFactor
	var wg sync.WaitGroup
	for i := 0; i < limit; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = readBody(t, ts.request(http.MethodPost, sid, hang(100+i), nil))
		}()
	}
	deadline := time.Now().Add(testWait)
	for ts.srv.admitted.Load() < int64(limit) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	resp := ts.request(http.MethodPost, sid, hang(999), nil)
	expectStatus(t, resp, http.StatusServiceUnavailable)
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("503 without Retry-After")
	}
	// Cancellations and answers still go through, and free the queue.
	expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":"x","result":{}}`, nil), http.StatusAccepted)
	for i := 0; i < limit; i++ {
		expectStatus(t, ts.request(http.MethodPost, sid, fmt.Sprintf(`{"jsonrpc":"2.0","method":"%s","params":{"requestId":%d}}`, mcp.NotificationCancelled, 100+i), nil), http.StatusAccepted)
	}
	wg.Wait()
	if n := ts.srv.admitted.Load(); n != 0 {
		t.Fatalf("%d requests still counted", n)
	}
	expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, nil), http.StatusOK)
}

// CloseIfIdle and the admission of a session are one decision.
func TestCloseIfIdleIsAtomicWithInitialize(t *testing.T) {
	ts := startServer(t, nil)
	sid := ts.initialize("2025-11-25", `{}`)
	if ts.srv.CloseIfIdle() {
		t.Fatal("closed with a session open")
	}
	// Still accepting.
	other := ts.initialize("2025-11-25", `{}`)
	expectStatus(t, ts.request(http.MethodDelete, sid, "", nil), http.StatusNoContent)
	expectStatus(t, ts.request(http.MethodDelete, other, "", nil), http.StatusNoContent)
	if !ts.srv.CloseIfIdle() {
		t.Fatal("not closed with no session")
	}
	// From that instant an initialize is refused, never accepted and cut.
	resp := ts.request(http.MethodPost, "", rawInit, nil)
	body := expectStatus(t, resp, http.StatusServiceUnavailable)
	if resp.Header.Get(HeaderSessionID) != "" || !strings.Contains(body, "shutting down") {
		t.Fatalf("initialize after CloseIfIdle: %s", body)
	}
	if n := ts.srv.SessionCount(); n != 0 {
		t.Fatalf("%d sessions", n)
	}
}

// Many initializes racing CloseIfIdle: every one either has a session that
// CloseIfIdle saw, or got 503.
func TestCloseIfIdleRace(t *testing.T) {
	// One connection per request: a spare idle connection of the shared
	// client would only slow the servers' shutdown down.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for round := 0; round < 20; round++ {
		ts := startServer(t, nil)
		var wg sync.WaitGroup
		got := make([]int, 8)
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, _ := http.NewRequest(http.MethodPost, ts.url, strings.NewReader(rawInit))
				req.Header.Set("Authorization", "Bearer "+testToken)
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				_ = readBody(t, resp)
				got[i] = resp.StatusCode
			}()
		}
		closed := ts.srv.CloseIfIdle()
		wg.Wait()
		accepted := 0
		for _, code := range got {
			if code == http.StatusOK {
				accepted++
			}
		}
		if closed && accepted != 0 {
			t.Fatalf("closed as idle, yet %d initialize(s) were accepted", accepted)
		}
	}
}

type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}
func (l *logCapture) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// A panicking handler answers an internal error, is logged at Error and
// gives its concurrency slot back.
func TestHandlerPanicIsReportedAndReleasesItsSlot(t *testing.T) {
	logs := &logCapture{}
	ts := startServer(t, func(o *Options) {
		o.MaxConcurrent = 1
		o.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelError}))
	})
	sid := ts.initialize("2025-03-26", `{}`)
	boom := func(_ context.Context, req *mcp.Request) {
		if req.Method == "boom" || req.Method == "notifications/boom" {
			panic("kaboom")
		}
	}
	ts.h.before.Store(&boom)
	for i := 0; i < 3; i++ {
		body := expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":9,"method":"boom"}`, nil), http.StatusOK)
		if !strings.Contains(body, `"code":-32603`) || !strings.Contains(body, `"id":9`) || strings.Contains(body, "kaboom") {
			t.Fatalf("panic answered with %s", body)
		}
	}
	// With one slot, a leaked one would block this forever.
	expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, nil), http.StatusOK)
	// In a batch, the other requests are still answered.
	body := expectStatus(t, ts.request(http.MethodPost, sid, `[{"jsonrpc":"2.0","id":10,"method":"boom"},{"jsonrpc":"2.0","id":11,"method":"ping"}]`, nil), http.StatusOK)
	if !strings.Contains(body, `"id":10`) || !strings.Contains(body, `"id":11`) {
		t.Fatalf("batch = %s", body)
	}
	// A panicking notification does not take the POST down either.
	expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","method":"notifications/boom"}`, nil), http.StatusAccepted)
	out := logs.String()
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "kaboom") || !strings.Contains(out, "robustness_test.go") {
		t.Fatalf("the panic was not logged at Error with its stack:\n%s", out)
	}
}

// rawPost sends only the headers of a POST announcing a body of size
// bytes, and returns the status the server answers without having
// received any of it.
func rawPost(t *testing.T, ts *testServer, sid string, size int64) int {
	t.Helper()
	conn, err := net.DialTimeout("tcp", ts.srv.Addr(), testWait)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(testWait))
	fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n", DefaultEndpoint, ts.srv.Addr(), testToken, size)
	if sid != "" {
		fmt.Fprintf(conn, "%s: %s\r\n", HeaderSessionID, sid)
	}
	fmt.Fprint(conn, "\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer before the body was sent: %v", err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

// The body of a request that cannot be served is never read.
func TestBodyIsNotReadForAnUnknownSession(t *testing.T) {
	ts := startServer(t, nil)
	if code := rawPost(t, ts, "no-such-session", 32<<20); code != http.StatusNotFound {
		t.Fatalf("unknown session: status %d before the body, want 404", code)
	}
	// Without a session only an initialize is possible: no large body.
	if code := rawPost(t, ts, "", 32<<20); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("no session: status %d before the body, want 413", code)
	}
	if code := rawPost(t, ts, "no-such-session", DefaultMaxBodyBytes+1); code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", code)
	}
}

// Large bodies are read a few at a time; anything up to 1 MiB, declared or
// not, never waits; and a slot is free again once the body is decoded,
// while the call it carried still runs.
func TestLargeBodiesAreBounded(t *testing.T) {
	ts := startServer(t, func(o *Options) { o.ReadTimeout = 300 * time.Millisecond })
	sid := ts.initialize("2025-11-25", `{}`)
	fill := func() {
		for i := 0; i < largeBodySlots; i++ {
			ts.srv.bodySem <- struct{}{}
		}
	}
	drain := func() {
		for i := 0; i < largeBodySlots; i++ {
			<-ts.srv.bodySem
		}
	}
	pad := strings.Repeat("x", smallBodyBytes)
	big := `{"jsonrpc":"2.0","id":3,"method":"ping","params":{"pad":"` + pad + `"}}`
	ping := `{"jsonrpc":"2.0","id":4,"method":"ping"}`
	// chunked sends body without a Content-Length.
	chunked := func(body string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, ts.url, io.NopCloser(strings.NewReader(body)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(HeaderSessionID, sid)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	fill()
	resp := ts.request(http.MethodPost, sid, big, nil)
	expectStatus(t, resp, http.StatusServiceUnavailable)
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("503 without Retry-After")
	}
	expectStatus(t, chunked(big), http.StatusServiceUnavailable)
	// Small requests, an undeclared length included, need no slot: a
	// cancellation or an answer is never held up.
	expectStatus(t, ts.request(http.MethodPost, sid, ping, nil), http.StatusOK)
	expectStatus(t, chunked(ping), http.StatusOK)
	expectStatus(t, chunked(`{"jsonrpc":"2.0","method":"`+mcp.NotificationCancelled+`","params":{"requestId":"none"}}`), http.StatusAccepted)
	drain()

	expectStatus(t, ts.request(http.MethodPost, sid, big, nil), http.StatusOK)
	expectStatus(t, chunked(big), http.StatusOK)

	// A large call that runs holds no slot.
	hang := `{"jsonrpc":"2.0","id":"big","method":"tools/call","params":{"name":"invoke_tool","arguments":{"server":"docs","tool":"hang","pad":"` + pad + `"}}}`
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = readBody(t, ts.request(http.MethodPost, sid, hang, nil))
	}()
	deadline := time.Now().Add(testWait)
	for ts.up.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ts.up.calls.Load() == 0 {
		t.Fatal("the large call never reached the upstream")
	}
	if n := len(ts.srv.bodySem); n != 0 {
		t.Fatalf("%d large-body slot(s) held while the call runs", n)
	}
	expectStatus(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","method":"`+mcp.NotificationCancelled+`","params":{"requestId":"big"}}`, nil), http.StatusAccepted)
	<-done
}

// A cancellation in the same POST as a slow notification is applied first.
func TestCancellationDoesNotWaitForANotificationHandler(t *testing.T) {
	ts := startServer(t, nil)
	sid := ts.initialize("2025-03-26", `{}`)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	slow := func(_ context.Context, req *mcp.Request) {
		if req.Method == "notifications/slow" {
			entered <- struct{}{}
			<-release
		}
	}
	ts.h.before.Store(&slow)
	go func() {
		_ = readBody(t, ts.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":"h1","method":"tools/call","params":{"name":"invoke_tool","arguments":{"server":"docs","tool":"hang"}}}`, nil))
	}()
	deadline := time.Now().Add(testWait)
	for ts.up.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = readBody(t, ts.request(http.MethodPost, sid, `[{"jsonrpc":"2.0","method":"notifications/slow"},{"jsonrpc":"2.0","method":"`+mcp.NotificationCancelled+`","params":{"requestId":"h1"}}]`, nil))
	}()
	select {
	case <-ts.up.canceled:
	case <-time.After(testWait):
		t.Fatal("the cancellation waited for the notification handler")
	}
	select {
	case <-entered:
	case <-time.After(testWait):
		t.Fatal("the notification never ran")
	}
	close(release)
	<-done
}

// A client opening sessions in a loop evicts the sessions it left unused,
// not the idle session of a client that works.
func TestInitializeFloodEvictsItsOwnUnusedSessions(t *testing.T) {
	ts := startServer(t, func(o *Options) {
		o.MaxSessions = 3
		o.SessionIdleTimeout = time.Hour
	})
	ping := `{"jsonrpc":"2.0","id":2,"method":"ping"}`
	real := ts.initialize("2025-11-25", `{}`)
	expectStatus(t, ts.request(http.MethodPost, real, ping, nil), http.StatusOK)
	time.Sleep(5 * time.Millisecond)
	// The flood: initialize, never anything else. Every one of them is more
	// recently active than the real session.
	var last string
	for i := 0; i < 20; i++ {
		resp := ts.request(http.MethodPost, "", rawInit, nil)
		expectStatus(t, resp, http.StatusOK)
		last = resp.Header.Get(HeaderSessionID)
	}
	if n := ts.srv.SessionCount(); n != 3 {
		t.Fatalf("%d sessions open, want 3", n)
	}
	expectStatus(t, ts.request(http.MethodPost, real, ping, nil), http.StatusOK)
	expectStatus(t, ts.request(http.MethodPost, last, ping, nil), http.StatusOK)
}
