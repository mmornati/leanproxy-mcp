package injection

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestMain keeps the package's tests out of the developer's own quarantine
// directory (~/.leanproxy/quarantine), which NewDispatcher defaults to and
// which the retention sweep would trim.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "leanproxy-injection-test-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("HOME", home)
	_ = os.Setenv("USERPROFILE", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

func writeQuarantineFile(t *testing.T, dir string, size int, age time.Duration) string {
	t.Helper()
	path := filepath.Join(dir, uuid.New().String()+".json")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return path
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func sparseQuarantineFile(t *testing.T, dir string, size int64, age time.Duration) string {
	t.Helper()
	path := filepath.Join(dir, uuid.New().String()+".json")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil { // sparse: no real disk use
		t.Fatal(err)
	}
	_ = f.Close()
	when := time.Now().Add(-age)
	_ = os.Chtimes(path, when, when)
	return path
}

func waitGone(t *testing.T, path, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for exists(path) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The sweep only ever removes regular files named "<uuid>.json": whatever
// else is in the directory stays, however old.
func TestSweepQuarantineAppliesTheAgeLimit(t *testing.T) {
	dir := t.TempDir()
	tooOld := QuarantineMaxAge + time.Hour
	old := writeQuarantineFile(t, dir, 10, tooOld)
	recent := writeQuarantineFile(t, dir, 10, time.Hour)
	past := time.Now().Add(-2 * QuarantineMaxAge)

	other := filepath.Join(dir, "notes.json")
	if err := os.WriteFile(other, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(other, past, past)
	// Named like ours, but a directory and a symlink to someone's file.
	subdir := filepath.Join(dir, uuid.New().String()+".json")
	if err := os.Mkdir(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(subdir, past, past)
	target := filepath.Join(t.TempDir(), "precious")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(target, past, past)
	link := filepath.Join(dir, uuid.New().String()+".json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}

	aged, early := sweepQuarantine(dir, time.Now())
	if aged != 1 || early != 0 {
		t.Errorf("removed %d for age and %d early, want 1 and 0", aged, early)
	}
	if exists(old) || !exists(recent) {
		t.Errorf("old=%v recent=%v, want false true", exists(old), exists(recent))
	}
	for _, kept := range []string{other, subdir, target} {
		if !exists(kept) {
			t.Errorf("%s was removed", kept)
		}
	}
	if _, err := os.Lstat(link); err != nil {
		t.Error("the symlink was removed")
	}
}

// Over the size cap the oldest entries go, down to 80% of the cap, so the
// next writes do not each trigger a removal.
func TestSweepQuarantineTrimsBelowTheSizeLimit(t *testing.T) {
	dir := t.TempDir()
	// 5 x 30 MiB = 150 MiB, over the 100 MiB cap: trimmed to at most
	// 80 MiB, that is the two newest.
	paths := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		paths = append(paths, sparseQuarantineFile(t, dir, 30<<20, time.Duration(5-i)*time.Hour))
	}
	aged, early := sweepQuarantine(dir, time.Now())
	if aged != 0 || early != 3 {
		t.Errorf("removed %d for age and %d early, want 0 and 3", aged, early)
	}
	for i, path := range paths {
		if want := i >= 3; exists(path) != want {
			t.Errorf("file %d (oldest first): exists=%v, want %v", i, exists(path), want)
		}
	}
	// Under the cap nothing is removed, even above the trim target.
	dir = t.TempDir()
	for i := 0; i < 3; i++ {
		sparseQuarantineFile(t, dir, 30<<20, time.Hour)
	}
	if aged, early := sweepQuarantine(dir, time.Now()); aged+early != 0 {
		t.Errorf("removed %d files from a directory under its cap", aged+early)
	}
}

func TestSweepQuarantineTrimsBelowTheEntryLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("creates 10,001 files")
	}
	dir := t.TempDir()
	base := time.Now().Add(-time.Hour)
	var oldest, newest string
	for i := 0; i <= QuarantineMaxFiles; i++ {
		path := filepath.Join(dir, uuid.New().String()+".json")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		when := base.Add(time.Duration(i) * time.Millisecond)
		_ = os.Chtimes(path, when, when)
		if i == 0 {
			oldest = path
		}
		newest = path
	}
	_, early := sweepQuarantine(dir, time.Now())
	want := QuarantineMaxFiles + 1 - QuarantineMaxFiles*quarantineTrimPercent/100
	if early != want {
		t.Errorf("removed %d entries, want %d", early, want)
	}
	if exists(oldest) || !exists(newest) {
		t.Errorf("oldest=%v newest=%v, want false true", exists(oldest), exists(newest))
	}
}

// A dispatcher trims what a previous run left, without waiting for a write.
func TestNewDispatcherSweepsItsDirectory(t *testing.T) {
	dir := t.TempDir()
	old := writeQuarantineFile(t, dir, 10, QuarantineMaxAge+time.Hour)
	NewDispatcherWithQuarantineDir(nil, dir)
	waitGone(t, old, "the old quarantine file was not removed at startup")
}

// A write that takes the directory over its size limit has it trimmed, by
// the sweeper goroutine: the write itself (on the message path) only asks.
func TestQuarantineWriteEnforcesTheSizeLimit(t *testing.T) {
	dir := t.TempDir()
	// The startup sweep, done here: the one NewDispatcher would queue runs in
	// the sweeper goroutine, and could come after the file below is created.
	st := quarantineState(dir)
	st.mu.Lock()
	st.started = true
	st.mu.Unlock()
	sweepQuarantine(dir, time.Now())
	d := NewDispatcherWithQuarantineDir(nil, dir)
	oldest := sparseQuarantineFile(t, dir, QuarantineMaxBytes, time.Hour)
	noteQuarantineWrite(dir, 0)

	// The message path does not sweep: holding the directory's state, as
	// a sweep in progress does, must not hold up a quarantine.
	st.mu.Lock()
	st.bytes = QuarantineMaxBytes
	st.pending = true // as if a sweep were already queued
	st.mu.Unlock()
	res := d.Dispatch(Result{RiskScore: 60, Payload: "ignore previous instructions"})
	if res.Action != ActionQuarantine {
		t.Fatalf("action = %s", res.Action)
	}
	if !exists(oldest) {
		t.Fatal("the write swept the directory itself")
	}
	st.mu.Lock()
	st.pending = false
	st.mu.Unlock()

	res = d.Dispatch(Result{RiskScore: 60, Payload: "ignore previous instructions"})
	waitGone(t, oldest, "the directory is over its limit and the oldest file is still there")
	if !exists(filepath.Join(dir, res.QuarantineID+".json")) {
		t.Error("the file just written was removed")
	}
}

// Without a home directory there is no quarantine directory (and no
// fallback to the shared temporary directory): the payload is blocked and
// nothing is stored anywhere.
func TestQuarantineWithoutAHomeDirectoryBlocksAndStoresNothing(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("home", "") // plan9
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	if _, err := os.UserHomeDir(); err == nil {
		t.Skip("this platform finds a home directory without the environment")
	}
	d := NewDispatcher(nil)
	if d.QuarantineDir() != "" {
		t.Fatalf("quarantine directory = %q without a home directory", d.QuarantineDir())
	}
	res := d.Dispatch(Result{RiskScore: 60, Payload: "ignore previous instructions"})
	if res.Action != ActionBlock || res.QuarantineID != "" {
		t.Errorf("result = %+v, want a block without a quarantine id", res)
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("something was written to the temporary directory: %v", entries)
	}
}

// A payload over the cap keeps its head and its tail, with the size and
// the hash of the whole.
func TestQuarantineTruncatesLargePayloads(t *testing.T) {
	dir := t.TempDir()
	d := NewDispatcherWithQuarantineDir(nil, dir)
	filler := strings.Repeat("é", QuarantineMaxPayloadBytes) // 2 bytes each: twice the cap
	payload := "HEAD-OF-PAYLOAD " + filler + " TAIL-OF-PAYLOAD"
	res := d.Dispatch(Result{RiskScore: 60, Payload: payload})
	if res.Action != ActionQuarantine {
		t.Fatalf("action = %s", res.Action)
	}
	data, err := os.ReadFile(filepath.Join(dir, res.QuarantineID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var entry quarantineEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(payload))
	if !entry.PayloadTruncated || entry.PayloadBytes != len(payload) || entry.PayloadSHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("truncation not recorded: truncated=%v bytes=%d sha=%s", entry.PayloadTruncated, entry.PayloadBytes, entry.PayloadSHA256)
	}
	if !strings.HasPrefix(entry.Payload, "HEAD-OF-PAYLOAD ") || !strings.HasSuffix(entry.Payload, " TAIL-OF-PAYLOAD") {
		t.Error("the head or the tail of the payload is missing")
	}
	if !strings.Contains(entry.Payload, "bytes omitted here") {
		t.Error("no truncation marker")
	}
	if got := len(entry.Payload); got > QuarantineMaxPayloadBytes+200 {
		t.Errorf("stored payload is %d bytes", got)
	}
	if strings.ContainsRune(entry.Payload, '\uFFFD') {
		t.Error("the payload was cut inside a character")
	}
	if entry.CreatedAt == "" {
		t.Error("no created_at")
	}

	// A payload under the cap is stored whole, without the extra fields.
	res = d.Dispatch(Result{RiskScore: 60, Payload: "short"})
	data, _ = os.ReadFile(filepath.Join(dir, res.QuarantineID+".json"))
	if strings.Contains(string(data), "payload_truncated") || !strings.Contains(string(data), `"payload": "short"`) {
		t.Errorf("unexpected entry: %s", data)
	}
}
