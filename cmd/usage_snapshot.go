package cmd

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/mmornati/leanproxy-mcp/internal/logx"
	"github.com/mmornati/leanproxy-mcp/pkg/usage"
)

// usageStore is the process-wide JSONL usage store (issue #324): every
// front end (`server run --stdio`, `server run --http`, `serve`) appends the
// same kind of snapshot to it, from pkg/metrics.Snapshot(), so `report`
// behaves identically no matter which front end produced the numbers.
var (
	usageStoreOnce sync.Once
	usageStore     *usage.Store
	usageSessionID string
	// usageRecorderMu guards usageRecorder and usageRecorderStore: the
	// recorder is rebuilt when a test swaps usageStore.
	usageRecorderMu    sync.Mutex
	usageRecorder      *usage.Recorder
	usageRecorderStore *usage.Store
)

// usageMaintenanceInterval is how often a running proxy prunes and compacts
// the usage store (it also does so once at start). Several times a day, so
// a day's file is compacted within hours of its day ending whenever the
// proxy happened to start.
const usageMaintenanceInterval = 6 * time.Hour

// usageRetentionEnv overrides the default 90-day retention (see the
// acceptance criteria: "old files are rotated and pruned (default 90 days,
// configurable)"). Accepts a positive integer number of days.
const usageRetentionEnv = "LEANPROXY_USAGE_RETENTION_DAYS"

// usageRetention returns the configured retention window, defaulting to
// usage.DefaultRetentionDays.
func usageRetention() time.Duration {
	if v := os.Getenv(usageRetentionEnv); v != "" {
		if days, err := strconv.Atoi(v); err == nil && days > 0 {
			return time.Duration(days) * 24 * time.Hour
		}
		slog.Warn("usage: ignoring invalid retention override", "env", usageRetentionEnv, "value", v)
	}
	return usage.DefaultRetentionDays * 24 * time.Hour
}

// initUsageStore opens the usage store once per process (idempotent: safe
// to call from every front end's startup path) and starts its maintenance
// (pruning old files, compacting closed days) in the background: at once,
// then every usageMaintenanceInterval for as long as the process runs.
// frontend labels the session id ("stdio", "http", "serve") so a report
// reading multiple days can tell which front end produced a record,
// without ever storing a payload.
func initUsageStore(frontend string) {
	usageStoreOnce.Do(func() {
		s, err := usage.NewStore()
		if err != nil {
			slog.Warn("usage: failed to open usage store, savings will not be recorded to disk", "error", err)
			return
		}
		usageStore = s
		usageSessionID = fmt.Sprintf("%s-%d-%d", frontend, os.Getpid(), time.Now().UTC().Unix())
		// In the background: the first pass after an upgrade compacts the
		// history a version that wrote a record every 5 seconds left
		// behind, which must not delay the start.
		go func() {
			defer logx.Recover(slog.Default(), "usage store maintenance")
			ticker := time.NewTicker(usageMaintenanceInterval)
			defer ticker.Stop()
			for {
				maintainUsageStore(s, usageRetention())
				<-ticker.C
			}
		}()
	})
}

// maintainUsageStore runs one maintenance pass and logs what it did.
func maintainUsageStore(s *usage.Store, retention time.Duration) {
	start := time.Now()
	res, err := s.Maintain(retention)
	if err != nil {
		slog.Warn("usage: store maintenance failed", "error", err, "dir", s.Dir())
	}
	if res.Pruned > 0 || res.Compacted > 0 {
		slog.Info("usage: store maintained", "dir", s.Dir(),
			"pruned_files", res.Pruned, "compacted_files", res.Compacted,
			"dropped_records", res.DroppedRecords, "reclaimed_bytes", res.ReclaimedBytes,
			"took", time.Since(start).Round(time.Millisecond))
	}
}

// flushUsageSnapshot offers the current process-wide counters
// (pkg/metrics.Snapshot) to the usage store. It is called on the cadence
// the status file updates on, but a record is only appended when the
// counters changed since the last one or usage.DefaultHeartbeat passed: an
// idle proxy no longer writes a full snapshot every 5 seconds.
func flushUsageSnapshot() { flushUsage(false) }

// flushUsageSnapshotNow appends a record unconditionally: once at startup
// and once at shutdown, so even a short-lived session (e.g. the benchmark
// harness) leaves a record behind for `report` to read and every session's
// last record carries its end time.
func flushUsageSnapshotNow() { flushUsage(true) }

func flushUsage(force bool) {
	store := usageStore
	if store == nil {
		return
	}
	usageRecorderMu.Lock()
	if usageRecorder == nil || usageRecorderStore != store {
		usageRecorder, usageRecorderStore = usage.NewRecorder(store, usageSessionID, 0), store
	}
	rec := usageRecorder
	usageRecorderMu.Unlock()
	if _, err := rec.Flush(force); err != nil {
		slog.Warn("usage: failed to append snapshot", "error", err)
	}
}
