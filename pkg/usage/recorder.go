package usage

import (
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/metrics"
)

// DefaultHeartbeat is how often a Recorder appends a record while the
// counters do not change.
//
// Records are cumulative, so an unchanged record adds no number to any
// report: it only says "this session was still running at that time". The
// readers use that in two places: `report --since T` covers the sessions
// with a record at or after T, and the dashboard's today / week-to-date
// windows count the sessions with a record in the window. Ten minutes keeps
// an idle proxy visible to both at a resolution nobody reads them at, for
// 144 records a day instead of the 17,280 a record every 5 seconds made.
const DefaultHeartbeat = 10 * time.Minute

// Recorder appends a session's snapshots to a Store sparsely: a record is
// written when the counters differ from the last record written, when
// DefaultHeartbeat has passed since it, or when forced (start, shutdown).
//
// The series it writes is, for every reader, equivalent to appending on
// every Flush: at any instant, the latest record written carries the same
// counters as the latest snapshot offered. Safe for concurrent use.
type Recorder struct {
	store     *Store
	sessionID string
	heartbeat time.Duration
	// snapshot and now are replaceable by tests.
	snapshot func() metrics.MetricsSnapshot
	now      func() time.Time

	mu      sync.Mutex
	written bool
	lastSum [sha256.Size]byte
	lastAt  time.Time
}

// NewRecorder returns a Recorder appending sessionID's snapshots
// (metrics.Snapshot) to store. A non-positive heartbeat means
// DefaultHeartbeat.
func NewRecorder(store *Store, sessionID string, heartbeat time.Duration) *Recorder {
	if heartbeat <= 0 {
		heartbeat = DefaultHeartbeat
	}
	return &Recorder{
		store:     store,
		sessionID: sessionID,
		heartbeat: heartbeat,
		snapshot:  metrics.Snapshot,
		now:       time.Now,
	}
}

// Flush offers the current counters to the store. It reports whether a
// record was appended: always with force, otherwise only when the counters
// changed since the last record or the heartbeat is due.
func (r *Recorder) Flush(force bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now().UTC()
	rec := NewRecord(r.sessionID)
	rec.Timestamp = now
	rec.Snapshot = r.snapshot()

	// The digest covers the counters only, not the timestamp.
	data, err := json.Marshal(rec.Snapshot)
	if err != nil {
		return false, err
	}
	sum := sha256.Sum256(data)
	if !force && r.written && sum == r.lastSum && now.Sub(r.lastAt) < r.heartbeat {
		return false, nil
	}
	if err := r.store.Append(rec); err != nil {
		return false, err
	}
	r.written, r.lastSum, r.lastAt = true, sum, now
	return true, nil
}
