package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGatewayHost stands for the machine: whether a gateway listens, and
// how many were started.
type fakeGatewayHost struct {
	up     atomic.Bool
	spawns atomic.Int32
	// bootTime is how long a spawned gateway takes to listen; dies makes
	// it exit instead.
	bootTime time.Duration
	dies     bool
}

func (h *fakeGatewayHost) starter(t *testing.T, lock string) *Starter {
	t.Helper()
	return &Starter{
		Addr:      "127.0.0.1:0",
		LockPath:  lock,
		LogFile:   "/log/daemon.log",
		Timeout:   2 * time.Second,
		Poll:      2 * time.Millisecond,
		Reachable: func(string) bool { return h.up.Load() },
		Spawn: func() (<-chan error, error) {
			h.spawns.Add(1)
			exited := make(chan error, 1)
			if h.dies {
				exited <- errors.New("exit status 1")
				return exited, nil
			}
			time.AfterFunc(h.bootTime, func() { h.up.Store(true) })
			return exited, nil
		},
	}
}

func TestGatewayStarterLeavesARunningGatewayAlone(t *testing.T) {
	h := &fakeGatewayHost{}
	h.up.Store(true)
	lock := filepath.Join(t.TempDir(), "lock")
	if err := h.starter(t, lock).Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.spawns.Load(); n != 0 {
		t.Fatalf("a running gateway was started again (%d spawns)", n)
	}
	if _, err := os.Stat(lock); err == nil {
		t.Fatal("the lock was taken although nothing had to start")
	}
}

func TestGatewayStarterStartsOneGatewayForManyClients(t *testing.T) {
	h := &fakeGatewayHost{bootTime: 30 * time.Millisecond}
	lock := filepath.Join(t.TempDir(), "sub", "lock")
	// Each starter is one `connect` process: they share only the lock.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		s := h.starter(t, lock)
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.Ensure(context.Background())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := h.spawns.Load(); n != 1 {
		t.Fatalf("%d gateways were started for 8 clients, want 1", n)
	}
	if _, err := os.Stat(lock); err == nil {
		t.Fatal("the start lock was left behind")
	}
}

func TestGatewayStarterReportsAGatewayThatDiesWhileStarting(t *testing.T) {
	h := &fakeGatewayHost{dies: true}
	lock := filepath.Join(t.TempDir(), "lock")
	err := h.starter(t, lock).Ensure(context.Background())
	if err == nil || !strings.Contains(err.Error(), "stopped while starting") || !strings.Contains(err.Error(), "/log/daemon.log") {
		t.Fatalf("want an error naming the log, got %v", err)
	}
	if _, statErr := os.Stat(lock); statErr == nil {
		t.Fatal("the start lock was left behind after a failed start")
	}
}

func TestGatewayStarterStopsWithItsContext(t *testing.T) {
	h := &fakeGatewayHost{bootTime: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	err := h.starter(t, filepath.Join(t.TempDir(), "lock")).Ensure(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}
