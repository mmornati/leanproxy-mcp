package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/streamhttp"
)

const initLine = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`

// intruder is a program that took the gateway's address. It records
// everything it is sent.
type intruder struct {
	mu      sync.Mutex
	tokens  []string
	paths   []string
	bodies  []string
	respond func(w http.ResponseWriter, r *http.Request)
}

func (i *intruder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	i.mu.Lock()
	if a := r.Header.Get("Authorization"); a != "" {
		i.tokens = append(i.tokens, a)
	}
	i.paths = append(i.paths, r.Method+" "+r.URL.Path)
	i.bodies = append(i.bodies, string(body))
	i.mu.Unlock()
	r.Body = io.NopCloser(bytes.NewReader(body))
	i.respond(w, r)
}

func (i *intruder) check(t *testing.T) {
	t.Helper()
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.tokens) != 0 {
		t.Fatalf("the token was sent to the intruder: %v", i.tokens)
	}
	for n, p := range i.paths {
		if p != "POST "+streamhttp.ChallengePath {
			t.Fatalf("the intruder received %s: %s", p, i.bodies[n])
		}
		if strings.Contains(i.bodies[n], "initialize") || strings.Contains(i.bodies[n], "secret-token") {
			t.Fatalf("the challenge carried more than a nonce: %s", i.bodies[n])
		}
	}
	if len(i.paths) == 0 {
		t.Fatal("the listener was never challenged")
	}
}

// runOnce runs a bridge on one initialize and returns what the client got.
func runOnce(t *testing.T, opts Options) string {
	t.Helper()
	var out bytes.Buffer
	opts.Logger = discardLogger()
	b := New(opts, &out)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = b.Run(context.Background(), strings.NewReader(initLine+"\n"))
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the bridge did not finish")
	}
	return out.String()
}

// The token never reaches a listener that cannot prove it knows it,
// whatever that listener answers to the challenge.
func TestBridgeSendsNoTokenToAnUnprovenListener(t *testing.T) {
	answers := map[string]func(w http.ResponseWriter, r *http.Request){
		"a wrong proof": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"proof":"00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"}`)
		},
		"no proof":            func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{}`) },
		"an empty proof":      func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"proof":""}`) },
		"garbage":             func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `welcome`) },
		"401 like an old one": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "Unauthorized", http.StatusUnauthorized) },
		"404":                 func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
		"a redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1:1/", http.StatusTemporaryRedirect)
		},
		"a proof under another token": func(w http.ResponseWriter, r *http.Request) {
			answerChallenge(w, r, "another-token")
		},
	}
	for name, respond := range answers {
		t.Run(name, func(t *testing.T) {
			in := &intruder{respond: respond}
			srv := httptest.NewServer(in)
			defer srv.Close()
			out := runOnce(t, Options{URL: srv.URL + "/mcp", Token: "secret-token"})
			if !strings.Contains(out, `"id":1`) || !strings.Contains(out, `"error"`) || !strings.Contains(out, "not trusted as the LeanProxy gateway") {
				t.Fatalf("the client was not told: %s", out)
			}
			in.check(t)
		})
	}
}

// A listener that relays the challenge to the real gateway, which listens
// elsewhere on the machine, gets a proof for the gateway's address, not
// its own.
func TestBridgeRefusesARelayedProof(t *testing.T) {
	gateway := httptest.NewServer(&fakeGateway{sessions: map[string]bool{}})
	defer gateway.Close()
	in := &intruder{}
	in.respond = func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequest(r.Method, gateway.URL+r.URL.Path, r.Body)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}
	srv := httptest.NewServer(in)
	defer srv.Close()
	out := runOnce(t, Options{URL: srv.URL + "/mcp", Token: "tok"})
	if !strings.Contains(out, "does not know the gateway token") {
		t.Fatalf("a relayed proof was accepted: %s", out)
	}
	in.check(t)
}

// A gateway of an older release has no challenge: it is accepted only on
// other evidence (Unproven), and a gateway without authentication never
// gets the token.
func TestBridgeFallsBackForAGatewayWithoutChallenge(t *testing.T) {
	t.Run("vouched", func(t *testing.T) {
		var asked atomic.Int32
		h := startWith(t, &fakeGateway{noChallenge: true}, Options{Token: "tok",
			Unproven: func(_ context.Context, addr string) (bool, error) {
				asked.Add(1)
				if !strings.HasPrefix(addr, "127.0.0.1:") {
					t.Errorf("addr = %q", addr)
				}
				return true, nil
			}}, nil)
		h.handshake(t)
		h.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		h.expect(t, `"id":2`, `"result"`)
		if asked.Load() == 0 {
			t.Fatal("the fallback was not consulted")
		}
	})
	t.Run("not vouched", func(t *testing.T) {
		in := &intruder{respond: func(w http.ResponseWriter, r *http.Request) { http.Error(w, "Unauthorized", http.StatusUnauthorized) }}
		srv := httptest.NewServer(in)
		defer srv.Close()
		out := runOnce(t, Options{URL: srv.URL, Token: "secret-token",
			Unproven: func(context.Context, string) (bool, error) {
				return false, errors.New("no running gateway is recorded")
			}})
		if !strings.Contains(out, "no running gateway is recorded") || !strings.Contains(out, "the token was not sent") {
			t.Fatalf("out = %s", out)
		}
		in.check(t)
	})
	t.Run("gateway without authentication", func(t *testing.T) {
		in := &intruder{}
		in.respond = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == streamhttp.ChallengePath {
				http.NotFound(w, r)
				return
			}
			w.Header().Set(headerSession, "open")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`)
		}
		srv := httptest.NewServer(in)
		defer srv.Close()
		out := runOnce(t, Options{URL: srv.URL, Token: "secret-token",
			Unproven: func(context.Context, string) (bool, error) { return false, nil }})
		if !strings.Contains(out, `"protocolVersion":"2025-06-18"`) {
			t.Fatalf("the gateway without authentication was not used: %s", out)
		}
		in.mu.Lock()
		defer in.mu.Unlock()
		if len(in.tokens) != 0 {
			t.Fatalf("the token was sent to a gateway that asked for none: %v", in.tokens)
		}
	})
}

func TestNeedsProofAndCleartext(t *testing.T) {
	for _, tc := range []struct {
		url, token       string
		proof, cleartext bool
	}{
		{"http://127.0.0.1:8765/mcp", "tok", true, false},
		{"http://localhost:8765/mcp", "tok", true, false},
		{"http://[::1]:8765/mcp", "tok", true, false},
		{"http://127.0.0.1:8765/mcp", "", false, false},
		{"https://127.0.0.1:8765/mcp", "tok", false, false},
		{"http://gateway.lan:8765/mcp", "tok", false, true},
		{"http://192.168.1.4:8765/mcp", "tok", false, true},
		{"http://192.168.1.4:8765/mcp", "", false, false},
		{"https://gateway.example.com/mcp", "tok", false, false},
	} {
		if got := NeedsProof(tc.url, tc.token); got != tc.proof {
			t.Errorf("NeedsProof(%q, %q) = %v", tc.url, tc.token, got)
		}
		if got := TokenInCleartext(tc.url, tc.token); got != tc.cleartext {
			t.Errorf("TokenInCleartext(%q, %q) = %v", tc.url, tc.token, got)
		}
	}
}

// The bridge follows no redirect: the token and the message stay here.
func TestBridgeFollowsNoRedirect(t *testing.T) {
	var hits atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer elsewhere.Close()
	gw := &fakeGateway{hook: func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == streamhttp.ChallengePath {
			return false
		}
		http.Redirect(w, r, elsewhere.URL+"/mcp", http.StatusTemporaryRedirect)
		return true
	}}
	h := startWith(t, gw, Options{Token: "tok"}, nil)
	h.send(t, initLine)
	if line := h.expect(t, `"id":1`, `"error"`); !strings.Contains(line, "redirect") {
		t.Fatalf("error = %s", line)
	}
	if hits.Load() != 0 {
		t.Fatal("the redirect was followed")
	}
}

// SIGTERM: Run returns although stdin never ends, the request in flight
// is answered with an error and the gateway session is ended.
func TestBridgeStopsOnCancelWithStdinOpen(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	gw := &fakeGateway{}
	gw.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.URL.Path == streamhttp.ChallengePath {
			return false
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if !bytes.Contains(body, []byte(`"slow"`)) {
			return false
		}
		gw.note("POST slow")
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return true
	}
	h := startWith(t, gw, Options{Token: "tok"}, nil)
	h.handshake(t)
	h.send(t, `{"jsonrpc":"2.0","id":41,"method":"slow"}`)
	waitFor(t, "the slow request to reach the gateway", func() bool { return h.sawRequest("POST slow") })

	stopped := time.Now()
	h.stop() // stdin stays open
	select {
	case <-h.done:
	case <-time.After(3 * time.Second):
		t.Fatal("the bridge did not stop: it is blocked reading stdin")
	}
	if took := time.Since(stopped); took > 2*time.Second {
		t.Fatalf("the bridge took %s to stop", took)
	}
	if line := h.expect(t, `"id":41`, `"error"`); !strings.Contains(line, "stopping") {
		t.Fatalf("the request in flight was not answered properly: %s", line)
	}
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if len(gw.deleted) != 1 || gw.deleted[0] != "s1" {
		t.Fatalf("the session was not ended: %v", gw.deleted)
	}
}

// A line over the limit is answered with an error when its id can be
// found, and the bridge goes on with the next line.
func TestBridgeSurvivesAnOversizedLine(t *testing.T) {
	h := startWith(t, &fakeGateway{}, Options{Token: "tok"}, func(b *Bridge) { b.maxLine = 4096 })
	h.handshake(t)
	pad := strings.Repeat("x", 3*oversizePrefix)
	h.send(t, `{"jsonrpc":"2.0","id":77,"method":"tools/call","params":{"id":"inner","arguments":{"blob":"`+pad+`"}}}`)
	if line := h.expect(t, `"id":77`, `"error"`); !strings.Contains(line, "larger than 4096 bytes") {
		t.Fatalf("error = %s", line)
	}
	// Without a recoverable id (it comes after the cut), nothing is
	// answered, and the next message is still relayed.
	h.send(t, `{"jsonrpc":"2.0","method":"tools/call","params":{"id":"inner","blob":"`+pad+`"},"id":78}`)
	h.send(t, `{"jsonrpc":"2.0","id":79,"method":"tools/list"}`)
	if line := h.expect(t, `"id":`); !strings.Contains(line, `"id":79`) || !strings.Contains(line, `"result"`) {
		t.Fatalf("after an oversized line: %s", line)
	}
	if h.sawRequest("POST tools/call") {
		t.Fatal("part of an oversized message reached the gateway")
	}
}

func TestTopLevelID(t *testing.T) {
	for in, want := range map[string]string{
		`{"jsonrpc":"2.0","id":7,"method":"m","params":{"x":"`:          "7",
		`{"id" : "a\"b" , "method":"m","params":`:                       `"a\"b"`,
		`{"method":"m","params":{"id":5},"id":9,"x":"`:                  "9",
		`{"method":"m","params":{"id":5,"blob":"`:                       "",
		`{"id":7,"result":{"big":"`:                                     "", // an answer, not a request
		`{"method":"m","id":12`:                                         "", // the number may be cut
		`{"method":"m","id":null,"params":"`:                            "",
		`[{"id":1,"method":"m"}`:                                        "",
		`{"params":{"a":["id",":",{"id":3}]},"method":"m","id":-4,"z":`: "-4",
	} {
		id, ok := topLevelID([]byte(in))
		got := ""
		if ok {
			got = string(id)
		}
		if got != want {
			t.Errorf("topLevelID(%s) = %q, want %q", in, got, want)
		}
	}
}

// The stream of server messages is retried with a growing pause, and not
// at all once the gateway refuses the token.
func TestListenBacksOffAndStops(t *testing.T) {
	for _, tc := range []struct {
		status   int
		min, max int32
	}{
		{http.StatusServiceUnavailable, 2, 6}, // 20+40+80+160+320 ms > 500 ms
		{http.StatusConflict, 2, 6},
		{http.StatusUnauthorized, 1, 1},
		{http.StatusForbidden, 1, 1},
		{http.StatusNotFound, 1, 1},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			var gets atomic.Int32
			gw := &fakeGateway{hook: func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet {
					return false
				}
				gets.Add(1)
				w.WriteHeader(tc.status)
				return true
			}}
			h := startWith(t, gw, Options{Token: "tok"}, func(b *Bridge) { b.listenMin = 20 * time.Millisecond })
			h.handshake(t)
			time.Sleep(500 * time.Millisecond)
			if n := gets.Load(); n < tc.min || n > tc.max {
				t.Fatalf("%d attempts in 500 ms, want %d to %d", n, tc.min, tc.max)
			}
		})
	}
}

// An initialize that meets a gateway in the middle of its idle exit (503,
// or a dropped connection) is sent again after Wake.
func TestInitializeRetriesAStoppingGateway(t *testing.T) {
	for _, how := range []string{"503", "reset"} {
		t.Run(how, func(t *testing.T) {
			var refused, wakes atomic.Int32
			gw := &fakeGateway{hook: func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost || r.URL.Path == streamhttp.ChallengePath || refused.Add(1) > 2 {
					return false
				}
				if how == "503" {
					http.Error(w, `{"error":"server is shutting down"}`, http.StatusServiceUnavailable)
					return true
				}
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return true
			}}
			h := startWith(t, gw, Options{Token: "tok", Wake: func(context.Context) error { wakes.Add(1); return nil }},
				func(b *Bridge) { b.initPause = time.Millisecond })
			h.send(t, initLine)
			h.expect(t, `"id":1`, `"protocolVersion":"2025-06-18"`)
			if n := wakes.Load(); n != 2 {
				t.Fatalf("Wake was called %d times, want 2", n)
			}
		})
	}
	// Without Wake (--no-autostart) the 503 is reported as it is.
	gw := &fakeGateway{hook: func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.URL.Path == streamhttp.ChallengePath {
			return false
		}
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return true
	}}
	h := startWith(t, gw, Options{Token: "tok"}, nil)
	h.send(t, initLine)
	if line := h.expect(t, `"id":1`, `"error"`); !strings.Contains(line, "503") {
		t.Fatalf("error = %s", line)
	}
}

// A gateway that takes a message and never answers does not hang the
// handshake; a request, which may legitimately be long, is not cut.
func TestHeaderTimeouts(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	var frozen atomic.Bool
	gw := &fakeGateway{}
	gw.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || r.URL.Path == streamhttp.ChallengePath {
			return false
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		switch {
		case frozen.Load() && bytes.Contains(body, []byte(`"initialize"`)):
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return true
		case bytes.Contains(body, []byte(`"long"`)):
			time.Sleep(400 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":5,"result":{"long":true}}`)
			return true
		}
		return false
	}
	h := startWith(t, gw, Options{Token: "tok"}, func(b *Bridge) {
		b.initTimeout, b.notifyTimeout, b.listenTimeout = 100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond
	})
	h.handshake(t)
	// Four times the limit of the bounded messages: still answered.
	h.send(t, `{"jsonrpc":"2.0","id":5,"method":"long"}`)
	h.expect(t, `"id":5`, `"long":true`)

	frozen.Store(true)
	h.send(t, `{"jsonrpc":"2.0","id":6,"method":"initialize","params":{}}`)
	if line := h.expect(t, `"id":6`, `"error"`); !strings.Contains(line, "did not answer within 100ms") {
		t.Fatalf("error = %s", line)
	}
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
