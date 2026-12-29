package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/metrics"
	"github.com/mmornati/leanproxy-mcp/pkg/usage"
)

// useUsageStore points the process-wide usage store at a temp directory for
// the test.
func useUsageStore(t *testing.T) *usage.Store {
	t.Helper()
	store, err := usage.NewStoreWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Under usageLiveMu: the summary goroutine an earlier test's endpoints
	// started may still be reading usageStore.
	usageLiveMu.Lock()
	prev, prevID := usageStore, usageSessionID
	usageStore, usageSessionID = store, "test-session"
	usageLiveMu.Unlock()
	t.Cleanup(func() {
		usageLiveMu.Lock()
		usageStore, usageSessionID = prev, prevID
		usageLiveMu.Unlock()
	})
	return store
}

// An idle proxy calls flushUsageSnapshot every statusPublishInterval; that
// must not append a record every time (it was 17,280 records a day).
func TestFlushUsageSnapshotOnlyAppendsOnChange(t *testing.T) {
	store := useUsageStore(t)
	metrics.SetResponseGovernorProvider(nil)
	metrics.SetResponseCacheProvider(nil)

	for i := 0; i < 50; i++ {
		flushUsageSnapshot()
	}
	recs, err := store.Load(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("50 flushes of unchanged counters appended %d records, want 1", len(recs))
	}
	if recs[0].SessionID != "test-session" || recs[0].PID != os.Getpid() {
		t.Errorf("unexpected record: %+v", recs[0])
	}

	// Shutdown always leaves a record, changed or not.
	flushUsageSnapshotNow()
	if recs, _ = store.Load(time.Time{}); len(recs) != 2 {
		t.Fatalf("a forced flush appended %d records in total, want 2", len(recs))
	}
}

func TestMaintainUsageStoreCompactsOldHistory(t *testing.T) {
	store := useUsageStore(t)
	day := time.Now().UTC().AddDate(0, 0, -2)
	for i := 0; i < 200; i++ {
		rec := usage.Record{Timestamp: day.Add(time.Duration(i) * time.Millisecond), SessionID: "old-dense"}
		if err := store.Append(rec); err != nil {
			t.Fatal(err)
		}
	}
	maintainUsageStore(store, usageRetention())
	recs, err := store.Load(time.Time{})
	if err != nil || len(recs) != 2 {
		t.Fatalf("after maintenance: %d records, %v; want the session's first and last", len(recs), err)
	}
}

func TestUsageStoreDirEnvOverride(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(t.TempDir(), "usage-elsewhere")
	t.Setenv("HOME", home)
	t.Setenv(usage.DirEnv, dir)
	store, err := usage.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	if store.Dir() != dir {
		t.Errorf("store dir = %s, want %s", store.Dir(), dir)
	}
}
