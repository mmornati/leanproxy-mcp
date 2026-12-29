package statusfile

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/internal/procinfo"
)

// A reader polling the status file while it is rewritten never sees a
// truncated or half-written file.
func TestStatusFileIsReplacedAtomically(t *testing.T) {
	t.Setenv(DirEnv, filepath.Join(t.TempDir(), "status"))
	store, err := NewFileStatusStore("stdio", nil)
	if err != nil {
		t.Fatal(err)
	}
	servers := make([]ServerStatus, 400)
	for i := range servers {
		servers[i] = ServerStatus{Name: fmt.Sprintf("server-%03d", i), Status: "running", Summary: "a reasonably long line of text to make the file large"}
	}
	store.UpdateServers(servers)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			servers[0].RequestCount = int64(i)
			store.UpdateServers(servers)
		}
	}()

	deadline := time.Now().Add(500 * time.Millisecond)
	reads := 0
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(store.GetFilePath())
		if err != nil {
			t.Fatalf("read %d: %v", reads, err)
		}
		var info StatusInfo
		if err := json.Unmarshal(data, &info); err != nil {
			t.Fatalf("read %d saw a partial file (%d bytes): %v", reads, len(data), err)
		}
		if len(info.Servers) != len(servers) {
			t.Fatalf("read %d saw %d servers, want %d", reads, len(info.Servers), len(servers))
		}
		reads++
	}
	close(stop)
	wg.Wait()
	if reads == 0 {
		t.Fatal("no read completed")
	}

	entries, err := os.ReadDir(filepath.Dir(store.GetFilePath()))
	if err != nil || len(entries) != 1 {
		t.Errorf("status dir holds %d entries (%v), want only the status file", len(entries), err)
	}
	if info, err := os.Stat(store.GetFilePath()); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Errorf("status file mode = %v, %v", info.Mode().Perm(), err)
	}
}

// An update that loses the race with the shutdown does not bring the file
// back after RemoveFile.
func TestRemoveFileIsFinal(t *testing.T) {
	t.Setenv(DirEnv, t.TempDir())
	store, err := NewFileStatusStore("stdio", nil)
	if err != nil {
		t.Fatal(err)
	}
	store.UpdateServers(nil)
	if _, err := os.Stat(store.GetFilePath()); err != nil {
		t.Fatalf("status file not written: %v", err)
	}
	store.RemoveFile()
	store.UpdateServers([]ServerStatus{{Name: "late"}})
	store.SetDashboard("http://127.0.0.1:9090")
	store.SetHTTPFrontend(&HTTPFrontendStatus{URL: "http://127.0.0.1:8765/mcp"})
	if _, err := os.Stat(store.GetFilePath()); !os.IsNotExist(err) {
		t.Fatalf("status file exists again after RemoveFile (err=%v)", err)
	}
}

// A file left by a dead proxy whose pid was given to another process is
// not reported as a running proxy.
func TestReadAllStatusRejectsAReusedPID(t *testing.T) {
	if !procinfo.Supported() {
		t.Skip("no process start time on " + runtime.GOOS)
	}
	dir := t.TempDir()
	write := func(name string, info StatusInfo) string {
		data, _ := json.Marshal(info)
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	own, _ := procinfo.StartToken(os.Getpid())

	// This test's own pid is certainly alive: only the start time tells
	// that the file was written by "another" process that had it before.
	stale := write(instanceFileName(os.Getpid()), StatusInfo{PID: os.Getpid(), ProcStart: own + "-earlier", ListenAddr: "stale"})
	all, err := readAllStatusIn(dir)
	if err != nil || len(all) != 0 {
		t.Fatalf("a file with another process's start time was reported live: %+v, %v", all, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("the stale file was not removed")
	}

	write(instanceFileName(os.Getpid()), StatusInfo{PID: os.Getpid(), ProcStart: own, ListenAddr: "live"})
	if all, _ := readAllStatusIn(dir); len(all) != 1 || all[0].ListenAddr != "live" {
		t.Fatalf("the live process's file was not reported: %+v", all)
	}

	// A file of an older version has no start time: the pid decides.
	write(instanceFileName(os.Getpid()), StatusInfo{PID: os.Getpid(), ListenAddr: "old-version"})
	if all, _ := readAllStatusIn(dir); len(all) != 1 || all[0].ListenAddr != "old-version" {
		t.Fatalf("a file without a start time was not reported: %+v", all)
	}
}

func TestNewStoreRecordsStartTimeAndTightensDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	dir := filepath.Join(t.TempDir(), "status")
	if err := os.MkdirAll(dir, 0755); err != nil { // as an older version created it
		t.Fatal(err)
	}
	t.Setenv(DirEnv, dir)
	t.Setenv("HOME", t.TempDir())
	store, err := NewFileStatusStore("stdio", nil)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(store.GetFilePath()) != dir {
		t.Errorf("status file %s is not under %s", store.GetFilePath(), dir)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0700 {
		t.Errorf("status dir mode = %v, %v; want 0700", info.Mode().Perm(), err)
	}
	store.UpdateServers(nil)
	all, err := ReadAllStatus()
	if err != nil || len(all) != 1 || all[0].PID != os.Getpid() {
		t.Fatalf("ReadAllStatus = %+v, %v", all, err)
	}
	if want, ok := procinfo.StartToken(os.Getpid()); ok && all[0].ProcStart != want {
		t.Errorf("proc_start = %q, want %q", all[0].ProcStart, want)
	}
}

func TestStaleTempFilesAreRemoved(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "proxy-1.json.1.tmp")
	fresh := filepath.Join(dir, "proxy-2.json.2.tmp")
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * staleTempAge)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	if _, err := readAllStatusIn(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("the stale temporary file was not removed")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("a temporary file in use was removed")
	}
}
