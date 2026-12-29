package usage

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/metrics"
)

// simSession is one proxy process in the dense-versus-sparse simulation: it
// runs from start to end and does one call every activeEvery ticks while
// tick%burst < busy (so it has long idle stretches).
type simSession struct {
	id         string
	start, end time.Time
	every      int
	tool       string
}

// counters returns the session's cumulative snapshot after n calls.
func (s simSession) counters(n int64) metrics.MetricsSnapshot {
	return cumulative(s.id, time.Time{}, 1000+100*n, 100+10*n, s.tool, n, 500*n, 120*n).Snapshot
}

// writeSeries replays the same snapshots into a dense store (one record per
// tick, what the proxy used to write) and a sparse one (through Recorder,
// what it writes now, with a forced record at start and at shutdown).
func writeSeries(t *testing.T, dense, sparse *Store, sessions []simSession, tick time.Duration) (denseN, sparseN int) {
	t.Helper()
	for _, s := range sessions {
		var now time.Time
		var calls int64
		rec := NewRecorder(sparse, s.id, 0)
		rec.now = func() time.Time { return now }
		rec.snapshot = func() metrics.MetricsSnapshot { return s.counters(calls) }

		i := 0
		for now = s.start; !now.After(s.end); now = now.Add(tick) {
			// Busy for 20 ticks out of every 200, idle otherwise.
			if i%200 < 20 && i%s.every == 0 {
				calls++
			}
			last := now.Add(tick).After(s.end)
			if err := dense.Append(Record{Timestamp: now, SessionID: s.id, Estimator: "chars/4", Snapshot: s.counters(calls)}); err != nil {
				t.Fatal(err)
			}
			denseN++
			wrote, err := rec.Flush(i == 0 || last)
			if err != nil {
				t.Fatal(err)
			}
			if wrote {
				sparseN++
			}
			i++
		}
	}
	return denseN, sparseN
}

// normalize removes what legitimately differs between two builds of the
// same report: when it was generated.
func normalize(r SavingsReport) SavingsReport {
	r.GeneratedAt = time.Time{}
	return r
}

// A sparse series (a record on change, a heartbeat, one at shutdown) and
// the dense one it replaces give the same report and the same dashboard
// windows, before and after compaction.
func TestSparseRecordsGiveTheSameTotalsAsDense(t *testing.T) {
	dense, err := NewStoreWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sparse, err := NewStoreWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// windowNow is Wednesday 2026-09-23 12:00 UTC.
	sessions := []simSession{
		// Runs across the week boundary and both midnights, up to now.
		{id: "http-1", start: time.Date(2026, 9, 20, 18, 0, 0, 0, time.UTC), end: windowNow, every: 1, tool: "github.search"},
		// Started yesterday, still running.
		{id: "stdio-2", start: time.Date(2026, 9, 22, 21, 30, 0, 0, time.UTC), end: windowNow, every: 3, tool: "fs.read_file"},
		// Ended yesterday.
		{id: "stdio-3", start: time.Date(2026, 9, 22, 8, 0, 0, 0, time.UTC), end: time.Date(2026, 9, 22, 15, 0, 0, 0, time.UTC), every: 2, tool: "fs.read_file"},
	}
	denseN, sparseN := writeSeries(t, dense, sparse, sessions, time.Minute)
	if sparseN*5 > denseN {
		t.Fatalf("sparse series is not sparse: %d records for %d dense ones", sparseN, denseN)
	}
	t.Logf("dense %d records, sparse %d", denseN, sparseN)

	compare := func(stage string) {
		t.Helper()
		sinces := []time.Time{
			{},
			time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 9, 22, 14, 59, 0, 0, time.UTC), // stdio-3 still running
			time.Date(2026, 9, 22, 15, 1, 0, 0, time.UTC),  // stdio-3 gone
			time.Date(2026, 9, 23, 11, 59, 30, 0, time.UTC),
		}
		for _, since := range sinces {
			d, err := dense.LatestPerSession(since)
			if err != nil {
				t.Fatal(err)
			}
			s, err := sparse.LatestPerSession(since)
			if err != nil {
				t.Fatal(err)
			}
			dr, sr := normalize(BuildSavingsReport(d, since, nil)), normalize(BuildSavingsReport(s, since, nil))
			if !reflect.DeepEqual(dr, sr) {
				t.Errorf("%s: report since %s differs:\ndense  %+v\nsparse %+v", stage, since.Format(time.RFC3339), dr, sr)
			}
			if since.IsZero() && (dr.SessionCount != 3 || dr.TotalSavedTokens == 0) {
				t.Errorf("%s: dense report is empty: %+v", stage, dr)
			}
		}

		dl := NewLive(dense)
		dl.now = func() time.Time { return windowNow }
		sl := NewLive(sparse)
		sl.now = func() time.Time { return windowNow }
		ds, err := dl.Summary()
		if err != nil {
			t.Fatal(err)
		}
		ss, err := sl.Summary()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(ds, ss) {
			t.Errorf("%s: dashboard windows differ:\ndense  %+v\nsparse %+v", stage, ds, ss)
		}
		if ds.Today.Sessions != 2 || ds.Week.Sessions != 3 || ds.Today.SavedTokens == 0 || ds.Week.SavedTokens <= ds.Today.SavedTokens {
			t.Errorf("%s: unexpected windows: today %+v week %+v", stage, ds.Today, ds.Week)
		}
	}
	compare("as written")

	// Compacting the closed days changes nothing for the readers and
	// shrinks the dense history.
	before := dirSize(t, dense.Dir())
	res, err := dense.Compact(windowNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sparse.Compact(windowNow); err != nil {
		t.Fatal(err)
	}
	after := dirSize(t, dense.Dir())
	if res.Compacted != 3 || res.DroppedRecords == 0 || before-after != res.ReclaimedBytes || after >= before/2 {
		t.Errorf("Compact = %+v, dir %d -> %d bytes", res, before, after)
	}
	compare("after compaction")

	// The three closed days keep two records per session.
	for day, want := range map[string]int{"2026-09-20": 2, "2026-09-21": 2, "2026-09-22": 6} {
		data, err := os.ReadFile(filepath.Join(dense.Dir(), filePrefix+day+fileSuffix))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(string(data), "\n"); got != want {
			t.Errorf("%s: %d records after compaction, want %d", day, got, want)
		}
	}

	// A second pass has nothing left to do.
	res, err = dense.Compact(windowNow)
	if err != nil || res.Compacted != 0 || res.DroppedRecords != 0 {
		t.Errorf("second Compact = %+v, %v", res, err)
	}
}

func dirSize(t *testing.T, dir string) int64 {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
	}
	return total
}

func TestRecorderWritesOnChangeHeartbeatAndForce(t *testing.T) {
	store, err := NewStoreWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	var calls int64
	rec := NewRecorder(store, "s", 0)
	rec.now = func() time.Time { return now }
	rec.snapshot = func() metrics.MetricsSnapshot { return simSession{id: "s", tool: "a.b"}.counters(calls) }

	flush := func(force, want bool, why string) {
		t.Helper()
		got, err := rec.Flush(force)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: Flush wrote = %v, want %v", why, got, want)
		}
	}
	flush(false, true, "first record")
	for i := 0; i < 100; i++ {
		now = now.Add(5 * time.Second)
		flush(false, false, "unchanged counters")
	}
	calls++
	now = now.Add(5 * time.Second)
	flush(false, true, "changed counters")
	now = now.Add(DefaultHeartbeat - time.Second)
	flush(false, false, "before the heartbeat")
	now = now.Add(time.Second)
	flush(false, true, "heartbeat")
	now = now.Add(time.Second)
	flush(true, true, "forced (shutdown)")

	recs, err := store.Load(time.Time{})
	if err != nil || len(recs) != 4 {
		t.Fatalf("Load = %d records, %v; want 4", len(recs), err)
	}
	if recs[3].Snapshot.ResponseGovernor.Results != 1 || recs[0].SessionID != "s" || recs[0].Estimator == "" {
		t.Errorf("unexpected records: %+v", recs)
	}
}

// Today's file (and one that closed less than the grace ago) is never
// rewritten: other processes are appending to it.
func TestCompactLeavesOpenDaysAlone(t *testing.T) {
	store, err := NewStoreWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 23, 0, 30, 0, 0, time.UTC)
	for i := 0; i < 50; i++ {
		for _, ts := range []time.Time{
			time.Date(2026, 9, 21, 10, 0, i, 0, time.UTC), // closed
			time.Date(2026, 9, 22, 10, 0, i, 0, time.UTC), // closed 30 minutes ago: within the grace
			time.Date(2026, 9, 23, 0, 0, i, 0, time.UTC),  // today
		} {
			if err := store.Append(cumulative("s", ts, int64(i), 0, "a.b", int64(i), 0, 0)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A truncated line (a crash mid-append) must not break the rewrite.
	closed := filepath.Join(store.Dir(), filePrefix+"2026-09-21"+fileSuffix)
	f, err := os.OpenFile(closed, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(f, `{"timestamp":"2026-09-21T10:`)
	f.Close()

	res, err := store.Compact(now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Compacted != 1 || res.DroppedRecords != 48 {
		t.Errorf("Compact = %+v, want 1 file and 48 dropped records", res)
	}
	count := func(day string) int {
		data, err := os.ReadFile(filepath.Join(store.Dir(), filePrefix+day+fileSuffix))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "\n")
	}
	if got := count("2026-09-21"); got != 2 {
		t.Errorf("closed day: %d records, want 2", got)
	}
	if got := count("2026-09-22"); got != 50 {
		t.Errorf("day within the grace: %d records, want 50", got)
	}
	if got := count("2026-09-23"); got != 50 {
		t.Errorf("today: %d records, want 50", got)
	}
	if info, err := os.Stat(closed); err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("compacted file mode = %v, %v", info.Mode().Perm(), err)
	}
	recs, err := store.Load(time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC))
	if err != nil || len(recs) != 102 {
		t.Fatalf("Load = %d, %v", len(recs), err)
	}
	if first, last := recs[0].Snapshot.Telemetry.SchemaNativeTokens, recs[1].Snapshot.Telemetry.SchemaNativeTokens; first != 0 || last != 49 {
		t.Errorf("kept records %d and %d, want the first (0) and the last (49)", first, last)
	}
	if entries, _ := os.ReadDir(store.Dir()); len(entries) != 3 {
		t.Errorf("leftover files in the store: %v", entries)
	}
}

func TestMaintainPrunesCompactsAndIsExclusive(t *testing.T) {
	store, err := NewStoreWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	old := now.AddDate(0, 0, -100)
	recent := now.AddDate(0, 0, -3)
	for i := 0; i < 10; i++ {
		for _, ts := range []time.Time{old, recent, now} {
			if err := store.Append(cumulative("s", truncateToDay(ts).Add(time.Duration(i)*time.Second), int64(i), 0, "a.b", 0, 0, 0)); err != nil {
				t.Fatal(err)
			}
		}
	}
	stale := filepath.Join(store.Dir(), "usage-2020-01-01.jsonl"+compactTmpSuffix)
	if err := os.WriteFile(stale, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}

	// Another process is maintaining the store: do nothing.
	lock := filepath.Join(store.Dir(), maintenanceLockName)
	if err := os.WriteFile(lock, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := store.Maintain(0)
	if err != nil || !res.Skipped || res.Pruned != 0 {
		t.Fatalf("Maintain under another process's lock = %+v, %v", res, err)
	}
	// Its lock is stale (it died): take over.
	past := time.Now().Add(-2 * maintenanceLockStale)
	if err := os.Chtimes(lock, past, past); err != nil {
		t.Fatal(err)
	}
	res, err = store.Maintain(0)
	if err != nil || res.Skipped || res.Pruned != 1 || res.Compacted != 1 || res.DroppedRecords != 8 {
		t.Fatalf("Maintain = %+v, %v", res, err)
	}
	for _, gone := range []string{lock, stale} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s still exists", filepath.Base(gone))
		}
	}
}

// LatestPerSession is Load reduced to each session's latest record, without
// holding the store in memory.
func TestLatestPerSessionMatchesLoad(t *testing.T) {
	store, err := NewStoreWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range windowRecords() {
		if err := store.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	for _, since := range []time.Time{{}, time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC), windowNow} {
		all, err := store.Load(since)
		if err != nil {
			t.Fatal(err)
		}
		got, err := store.LatestPerSession(since)
		if err != nil {
			t.Fatal(err)
		}
		if want := latestPerSession(all); !reflect.DeepEqual(got, want) && (len(got) != 0 || len(want) != 0) {
			t.Errorf("since %s:\n got %+v\nwant %+v", since.Format(time.RFC3339), got, want)
		}
	}
}

func TestDefaultDirHonorsEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(DirEnv, "")
	if dir, err := DefaultDir(); err != nil || dir != filepath.Join(home, ".leanproxy", "usage") {
		t.Errorf("DefaultDir = %q, %v", dir, err)
	}
	override := filepath.Join(t.TempDir(), "elsewhere")
	t.Setenv(DirEnv, override)
	store, err := NewStore()
	if err != nil || store.Dir() != override {
		t.Fatalf("NewStore dir = %v, %v; want %s", store, err, override)
	}
	if _, err := os.Stat(filepath.Join(home, ".leanproxy")); !os.IsNotExist(err) {
		t.Error("the home directory was touched despite " + DirEnv)
	}
}
