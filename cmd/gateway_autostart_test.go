package cmd

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestConnectAutostart(t *testing.T) {
	const local = "http://127.0.0.1:8765/mcp"
	tests := []struct {
		name        string
		noAutostart bool
		endpoint    string
		service     bool
		want        bool
	}{
		{name: "default", endpoint: local, want: true},
		{name: "another local port", endpoint: "http://localhost:9000/mcp", want: true},
		{name: "--no-autostart", endpoint: local, noAutostart: true},
		{name: "a gateway on another machine", endpoint: "http://192.0.2.1:8765/mcp"},
		{name: "not a URL", endpoint: "127.0.0.1:8765"},
		{name: "the service owns the gateway", endpoint: local, service: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := connectAutostart(tt.noAutostart, tt.endpoint, tt.service); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewConnectStarter(t *testing.T) {
	home := t.TempDir()
	s, err := newConnectStarter("http://127.0.0.1:8765/mcp", home, time.Minute, "off", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Addr != "127.0.0.1:8765" || !strings.HasPrefix(s.LockPath, home) {
		t.Fatalf("unexpected starter: addr %q, lock %q", s.Addr, s.LockPath)
	}
	for name, tt := range map[string]struct {
		endpoint, dashboard string
		idle                time.Duration
	}{
		"a gateway on another machine": {endpoint: "http://192.0.2.1:8765/mcp", dashboard: "off"},
		"a public dashboard":           {endpoint: "http://127.0.0.1:8765/mcp", dashboard: "0.0.0.0:9090"},
		"a negative idle time":         {endpoint: "http://127.0.0.1:8765/mcp", dashboard: "off", idle: -time.Second},
		"not a URL":                    {endpoint: "127.0.0.1:8765", dashboard: "off"},
	} {
		if _, err := newConnectStarter(tt.endpoint, home, tt.idle, tt.dashboard, "", nil); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestWaitIdle(t *testing.T) {
	// Clients until `busy` drops: the idle period only starts then.
	var busy atomic.Bool
	busy.Store(true)
	count := func() int {
		if busy.Load() {
			return 1
		}
		return 0
	}
	closeIfIdle := func() bool { return !busy.Load() }
	done := make(chan bool, 1)
	go func() {
		done <- waitIdle(context.Background(), count, closeIfIdle, 40*time.Millisecond, 5*time.Millisecond)
	}()
	select {
	case <-done:
		t.Fatal("stopped while a client was connected")
	case <-time.After(120 * time.Millisecond):
	}
	busy.Store(false)
	left := time.Now()
	select {
	case idle := <-done:
		if !idle {
			t.Fatal("waitIdle reported a canceled context")
		}
		if waited := time.Since(left); waited < 30*time.Millisecond {
			t.Fatalf("stopped %s after the last client left, before the idle period", waited)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not stop once idle")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitIdle(ctx, func() int { return 0 }, func() bool { return true }, time.Hour, time.Millisecond) {
		t.Fatal("a canceled wait reported idle")
	}
}

// A client that arrives between the last tick and the decision keeps the
// gateway up: the decision belongs to closeIfIdle, and a refusal starts
// the idle period over.
func TestWaitIdleDefersToCloseIfIdle(t *testing.T) {
	var asked atomic.Int32
	var first, second time.Time
	closeIfIdle := func() bool {
		if asked.Add(1) == 1 {
			first = time.Now()
			return false // a session was opened just now
		}
		second = time.Now()
		return true
	}
	done := make(chan bool, 1)
	go func() {
		done <- waitIdle(context.Background(), func() int { return 0 }, closeIfIdle, 40*time.Millisecond, 5*time.Millisecond)
	}()
	select {
	case idle := <-done:
		if !idle || asked.Load() != 2 {
			t.Fatalf("idle=%v after %d decisions, want true after 2", idle, asked.Load())
		}
		if gap := second.Sub(first); gap < 30*time.Millisecond {
			t.Fatalf("asked again %s after a refusal, before a new idle period", gap)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not stop once closeIfIdle agreed")
	}
}

func TestCheckIdleExit(t *testing.T) {
	if err := checkIdleExit(0, ""); err != nil {
		t.Fatal(err)
	}
	if err := checkIdleExit(time.Minute, "127.0.0.1:8765"); err != nil {
		t.Fatal(err)
	}
	if checkIdleExit(time.Minute, "") == nil {
		t.Fatal("--idle-exit was accepted without --http")
	}
	if checkIdleExit(-time.Second, "127.0.0.1:8765") == nil {
		t.Fatal("a negative --idle-exit was accepted")
	}
}
