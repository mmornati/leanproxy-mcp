package logx

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRotatingFileRotatesAtMaxBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.log")
	r, err := OpenRotating(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	line := bytes.Repeat([]byte("x"), 64<<10)
	for i := 0; i < 40; i++ { // 2.5 MiB in all
		if _, err := r.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	cur, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("no rotated file: %v", err)
	}
	// Each file stays within maxBytes plus one check interval.
	limit := int64(1<<20 + rotateCheckBytes + len(line))
	if cur.Size() > limit || old.Size() > limit {
		t.Fatalf("files too big: current %d, rotated %d, limit %d", cur.Size(), old.Size(), limit)
	}
}

func TestRotatingFileRotatesOversizedFileOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.log")
	if err := os.WriteFile(path, bytes.Repeat([]byte("y"), 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := OpenRotating(path, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatalf("current file not restarted: %v %v", info, err)
	}
	if info, err := os.Stat(path + ".1"); err != nil || info.Size() != 4096 {
		t.Fatalf("old content not kept in .1: %v %v", info, err)
	}
}

func TestRotatingFileFollowsAnotherProcessRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.log")
	a, err := OpenRotating(path, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.Write([]byte("before\n")); err != nil {
		t.Fatal(err)
	}
	// Another process rotates the file.
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// After the next check, a writes to the new file, not to .1.
	a.mu.Lock()
	a.sinceCheck = rotateCheckBytes
	a.mu.Unlock()
	if _, err := a.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "after\n" {
		t.Fatalf("new file holds %q, want %q", got, "after\n")
	}
}

// Two processes find the file too big at the same moment: only one of them
// rotates it. The other, which decided on what it saw before, looks again
// under the lock and must not move the new file over the full one.
func TestRotatingFileDoesNotRotateTwice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.log")
	const limit = 64
	a, err := OpenRotating(path, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := OpenRotating(path, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	full := strings.Repeat("x", limit) + "\n"
	if _, err := a.Write([]byte(full)); err != nil {
		t.Fatal(err)
	}
	// Both saw the file over its limit; a rotates first, then writes.
	a.mu.Lock()
	a.rotate()
	a.mu.Unlock()
	if _, err := a.Write([]byte("first line of the new file\n")); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.rotate()
	b.mu.Unlock()

	backup, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if string(backup) != full {
		t.Fatalf("the backup holds %q: the second rotation replaced the full log", backup)
	}
	// And b follows the rotation.
	if _, err := b.Write([]byte("from b\n")); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "first line of the new file\nfrom b\n" {
		t.Fatalf("current file holds %q", got)
	}
	if _, err := os.Stat(path + ".lock"); !os.IsNotExist(err) {
		t.Error("the rotation lock was left behind")
	}
}

// While another process holds the rotation lock nothing is renamed; a lock
// left by a dead process is replaced.
func TestRotatingFileRotationLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.log")
	r, err := OpenRotating(path, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := os.WriteFile(path+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write([]byte("0123456789\n")); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.check()
	r.mu.Unlock()
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatal("rotated while another process held the lock")
	}

	stale := time.Now().Add(-2 * rotateLockStale)
	if err := os.Chtimes(path+".lock", stale, stale); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.check()
	r.mu.Unlock()
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("a stale lock kept the file from being rotated: %v", err)
	}
}

// A process that writes little still notices, after rotateCheckInterval,
// that the file was rotated by another.
func TestRotatingFileChecksByTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.log")
	a, err := OpenRotating(path, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.lastCheck = time.Now().Add(-2 * rotateCheckInterval)
	a.mu.Unlock()
	if _, err := a.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "after\n" {
		t.Fatalf("the line went to the rotated file (new file holds %q)", got)
	}
}

func TestCapAppendFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log.stderr")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Repeat("a", 100) + strings.Repeat("b", 50)); err != nil {
		t.Fatal(err)
	}

	// Under the cap, or not the file behind the descriptor: left alone.
	if cut, err := CapAppendFile(f, path, 150); cut || err != nil {
		t.Fatalf("cut=%v err=%v for a file at its cap", cut, err)
	}
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte(strings.Repeat("z", 500)), 0o600); err != nil {
		t.Fatal(err)
	}
	if cut, err := CapAppendFile(f, other, 50); cut || err != nil {
		t.Fatalf("cut=%v err=%v for a file that is not behind the descriptor", cut, err)
	}
	if cut, err := CapAppendFile(f, filepath.Join(dir, "missing"), 50); cut || err != nil {
		t.Fatalf("cut=%v err=%v for a missing file", cut, err)
	}

	cut, err := CapAppendFile(f, path, 50)
	if !cut || err != nil {
		t.Fatalf("cut=%v err=%v", cut, err)
	}
	if got, _ := os.ReadFile(path + ".1"); string(got) != strings.Repeat("b", 50) {
		t.Fatalf("backup holds %q, want the last 50 bytes", got)
	}
	// The writer, in append mode, continues at the start of the emptied file.
	if _, err := f.WriteString("next\n"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "next\n" {
		t.Fatalf("file holds %q after the cut", got)
	}
}
