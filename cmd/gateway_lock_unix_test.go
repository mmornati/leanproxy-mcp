//go:build !windows

package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The lock is held by another connect that never finishes. (It used to be
// enough to write the lock file: now the lock is an flock, so the test
// holds a real one.)
func TestGatewayStarterTimesOutBehindAStuckStarter(t *testing.T) {
	h := &fakeGatewayHost{}
	lock := filepath.Join(t.TempDir(), "lock")
	release, err := lockGatewayStart(lock)
	if err != nil || release == nil {
		t.Fatalf("cannot take the lock: %v", err)
	}
	defer release()
	s := h.starter(t, lock)
	s.timeout = 50 * time.Millisecond
	err = s.ensure(context.Background())
	if err == nil || !strings.Contains(err.Error(), "did not come up") {
		t.Fatalf("want a timeout, got %v", err)
	}
	if n := h.spawns.Load(); n != 0 {
		t.Fatalf("a gateway was started while another connect held the lock (%d spawns)", n)
	}
}

// A lock file left by a connect that died is not a lock, however recent
// it is: nobody waits for it to age. (The file used to count as held
// until it was older than the start timeout; this test replaces the one
// that aged it with Chtimes.)
func TestGatewayStarterIgnoresALeftoverLockFile(t *testing.T) {
	h := &fakeGatewayHost{}
	lock := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(lock, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := h.starter(t, lock)
	s.timeout = 2 * time.Second
	if err := s.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.spawns.Load(); n != 1 {
		t.Fatalf("%d spawns behind a leftover lock file, want 1", n)
	}
	if _, err := os.Stat(lock); err == nil {
		t.Fatal("the start lock was left behind")
	}
}

func TestGatewayStartLockExcludes(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "lock")
	first, err := lockGatewayStart(lock)
	if err != nil || first == nil {
		t.Fatalf("first lock: %v", err)
	}
	if second, err := lockGatewayStart(lock); err != nil || second != nil {
		t.Fatalf("the lock was taken twice (err %v)", err)
	}
	first()
	if _, err := os.Stat(lock); err == nil {
		t.Fatal("the lock file was left behind")
	}
	again, err := lockGatewayStart(lock)
	if err != nil || again == nil {
		t.Fatalf("the lock is not free after its release: %v", err)
	}
	again()

	// Many at once, many times: never two holders, and release-by-remove
	// never lets a locker keep a lock on a file that is gone.
	var holders, max atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				release, err := lockGatewayStart(lock)
				if err != nil {
					t.Error(err)
					return
				}
				if release == nil {
					continue
				}
				if n := holders.Add(1); n > max.Load() {
					max.Store(n)
				}
				holders.Add(-1)
				release()
			}
		}()
	}
	wg.Wait()
	if max.Load() != 1 {
		t.Fatalf("%d holders at once", max.Load())
	}
}

// The kernel frees the lock of a holder that dies without releasing it.
func TestGatewayStartLockDiesWithItsHolder(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "lock")
	if os.Getenv("LEANPROXY_TEST_HOLD_LOCK") != "" {
		release, err := lockGatewayStart(os.Getenv("LEANPROXY_TEST_HOLD_LOCK"))
		if err != nil || release == nil {
			os.Exit(3)
		}
		_, _ = os.Stdout.WriteString("held\n")
		time.Sleep(time.Minute) // killed long before
		return
	}
	child := exec.Command(os.Args[0], "-test.run=^TestGatewayStartLockDiesWithItsHolder$")
	child.Env = append(os.Environ(), "LEANPROXY_TEST_HOLD_LOCK="+lock)
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	buf := make([]byte, 5)
	if _, err := out.Read(buf); err != nil || string(buf) != "held\n" {
		t.Fatalf("the child did not take the lock: %q %v", buf, err)
	}
	if release, err := lockGatewayStart(lock); err != nil || release != nil {
		t.Fatalf("the lock is not held by the child (err %v)", err)
	}
	_ = child.Process.Kill()
	_ = child.Wait()
	// The file is still there, fresh: the old rule would wait for it to age.
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("expected the leftover file: %v", err)
	}
	release, err := lockGatewayStart(lock)
	if err != nil || release == nil {
		t.Fatalf("the lock of a dead holder was not freed: %v", err)
	}
	release()
}
