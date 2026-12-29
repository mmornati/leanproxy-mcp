// Package usage is the auditable savings record store (issue #324): an
// append-only, offline, per-day JSONL log of the real counters the proxy
// already records (pkg/metrics.Snapshot: the response governor's
// GovernorStats, the telemetry counters, and the cost tracker's
// breakdown). It never stores a payload, argument or secret — only
// numbers, server/tool names and timestamps — so `leanproxy-mcp report`
// can rebuild an auditable savings report without a live process and
// without re-estimating anything that was not actually measured.
package usage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/metrics"
	"github.com/mmornati/leanproxy-mcp/pkg/reporter"
)

// DefaultRetentionDays is how long usage files are kept before Prune
// removes them, matching the acceptance criteria's default of 90 days.
const DefaultRetentionDays = 90

// dayLayout names one JSONL file per calendar day (UTC), so rotation and
// pruning are just filename comparisons.
const dayLayout = "2006-01-02"

const filePrefix = "usage-"
const fileSuffix = ".jsonl"

// Record is one point-in-time snapshot of the real counters the proxy has
// recorded, appended to the usage store. Estimator names the token-counting
// heuristic every *_tokens field in Snapshot was computed with
// (reporter.DefaultCharsPerToken, "chars/4"): the same primitive the
// runtime cost tracker, the response governor and the benchmark harness
// all use, so runtime accounting and harness numbers are directly
// comparable.
type Record struct {
	Timestamp time.Time `json:"timestamp"`
	SessionID string    `json:"session_id"`
	PID       int       `json:"pid"`
	Estimator string    `json:"estimator"`

	Snapshot metrics.MetricsSnapshot `json:"snapshot"`
}

// NewRecord builds a Record from the process-global counters
// (metrics.Snapshot) at the moment it is called. sessionID identifies the
// front-end run (e.g. the status file's PID-derived id); it is never a
// payload or a secret.
func NewRecord(sessionID string) Record {
	return Record{
		Timestamp: time.Now().UTC(),
		SessionID: sessionID,
		PID:       os.Getpid(),
		Estimator: fmt.Sprintf("chars/%d", int(reporter.DefaultCharsPerToken)),
		Snapshot:  metrics.Snapshot(),
	}
}

// Store is the JSONL usage log: one file per UTC day under its directory,
// mode 0600, append-only.
type Store struct {
	dir string
}

// DirEnv overrides the usage store directory, like LEANPROXY_TOOLCACHE_DIR
// does for the tool cache. Tests (and operators who want the store
// elsewhere) set it; when unset the store lives in $HOME/.leanproxy/usage.
const DirEnv = "LEANPROXY_USAGE_DIR"

// DefaultDir returns the usage store directory: LEANPROXY_USAGE_DIR when
// set, otherwise $HOME/.leanproxy/usage. HOME is matched the same way
// pkg/statusfile does: os.UserHomeDir first, falling back to the OS user
// database, so a sandboxed HOME (tests, the benchmark harness) never
// touches the real one.
func DefaultDir() (string, error) {
	if dir := os.Getenv(DirEnv); dir != "" {
		return filepath.Clean(dir), nil
	}
	home, err := homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".leanproxy", "usage"), nil
}

// NewStore returns a Store rooted at DefaultDir (creating it if needed).
func NewStore() (*Store, error) {
	dir, err := DefaultDir()
	if err != nil {
		return nil, err
	}
	return NewStoreWithDir(dir)
}

// NewStoreWithDir returns a Store rooted at dir (creating it if needed).
// Tests and --usage-dir use this to avoid touching the real home directory.
func NewStoreWithDir(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("usage: create usage dir: %w", err)
	}
	return &Store{dir: dir}, nil
}

// Dir returns the store's root directory.
func (s *Store) Dir() string { return s.dir }

// Append writes one record to the day's file (UTC), creating it at mode
// 0600 if needed. Concurrent-safe across processes: each write is a single
// O_APPEND write of one JSON line, which is atomic for lines under the
// platform pipe buffer size on POSIX systems.
func (s *Store) Append(rec Record) error {
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	}
	path := s.pathForDay(rec.Timestamp)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("usage: open %s: %w", path, err)
	}
	defer f.Close()

	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("usage: marshal record: %w", err)
	}
	line = append(line, '\n')
	if _, err := f.Write(line); err != nil {
		return fmt.Errorf("usage: write %s: %w", path, err)
	}
	return nil
}

func (s *Store) pathForDay(t time.Time) string {
	return filepath.Join(s.dir, filePrefix+t.UTC().Format(dayLayout)+fileSuffix)
}

// Load returns every record with Timestamp >= since (UTC), sorted oldest
// first. A zero since loads every retained record. Malformed lines are
// skipped rather than failing the whole load (one truncated write, e.g.
// from a crash mid-append, should not lose the rest of the day).
//
// Load holds every matching record in memory: use it for a bounded window
// (tests, tools). A report over the whole store uses LatestPerSession,
// whose memory is bounded by the number of sessions instead.
func (s *Store) Load(since time.Time) ([]Record, error) {
	var records []Record
	err := s.scan(since, func(_ recordKey, line []byte) error {
		var rec Record
		if json.Unmarshal(line, &rec) == nil {
			records = append(records, rec)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(records, func(i, j int) bool { return records[i].Timestamp.Before(records[j].Timestamp) })
	return records, nil
}

// LatestPerSession returns, for every session with a record at or after
// since (a zero since: every retained record), that session's latest such
// record, sorted by session id. It is what BuildSavingsReport reduces a
// full Load to, computed in one streaming pass: only one raw line per
// session is held at a time, so a store of any size is read in memory
// proportional to its number of sessions.
func (s *Store) LatestPerSession(since time.Time) ([]Record, error) {
	type latest struct {
		ts   time.Time
		line []byte
	}
	bySession := map[string]*latest{}
	err := s.scan(since, func(key recordKey, line []byte) error {
		cur, ok := bySession[key.SessionID]
		if ok && !key.Timestamp.After(cur.ts) {
			return nil
		}
		if !ok {
			cur = &latest{}
			bySession[key.SessionID] = cur
		}
		cur.ts = key.Timestamp
		cur.line = append(cur.line[:0], line...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(bySession))
	for _, l := range bySession {
		var rec Record
		if json.Unmarshal(l.line, &rec) != nil {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out, nil
}

// recordKey is the part of a Record decoded for every line.
type recordKey struct {
	Timestamp time.Time `json:"timestamp"`
	SessionID string    `json:"session_id"`
}

// maxRecordLineBytes bounds one record line; a longer one is skipped like
// any other malformed line.
const maxRecordLineBytes = 8 * 1024 * 1024

// scan calls fn with every well-formed record line whose timestamp is at or
// after since (zero: all), file by file in day order, without holding more
// than one line in memory. The line passed to fn is only valid during the
// call.
func (s *Store) scan(since time.Time, fn func(key recordKey, line []byte) error) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("usage: read usage dir: %w", err)
	}

	sinceUTC := since.UTC()
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		day, ok := parseDayFile(e.Name())
		if !ok {
			continue
		}
		// A whole day is skippable only when it ends before since's day
		// (the file holds no timestamp finer than the day in its name).
		if !since.IsZero() && day.Add(24*time.Hour).Before(truncateToDay(sinceUTC)) {
			continue
		}
		err := scanFile(filepath.Join(s.dir, e.Name()), func(key recordKey, line []byte) error {
			if !since.IsZero() && key.Timestamp.Before(sinceUTC) {
				return nil
			}
			return fn(key, line)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// scanFile calls fn with the key and raw bytes of every well-formed line of
// path. A malformed, truncated or oversized line is skipped.
func scanFile(path string, fn func(key recordKey, line []byte) error) error {
	f, err := os.Open(path) // #nosec G304 -- a usage-<day>.jsonl name under the store's own directory
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("usage: open %s: %w", path, err)
	}
	defer f.Close()

	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, tooLong, err := readLine(r)
		if len(line) > 0 && !tooLong {
			var key recordKey
			if json.Unmarshal(line, &key) == nil && (key.SessionID != "" || !key.Timestamp.IsZero()) {
				if ferr := fn(key, line); ferr != nil {
					return ferr
				}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("usage: read %s: %w", path, err)
		}
	}
}

// readLine reads one line (without its newline, surrounding blanks
// trimmed). A line over maxRecordLineBytes is consumed and reported as
// tooLong without being kept in memory.
func readLine(r *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		chunk, rerr := r.ReadSlice('\n')
		if !tooLong {
			if len(line)+len(chunk) > maxRecordLineBytes {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		return bytes.TrimSpace(line), tooLong, rerr
	}
}

// Prune removes usage files whose whole day is older than retention
// (default DefaultRetentionDays), relative to now (UTC). It returns the
// number of files removed.
func (s *Store) Prune(retention time.Duration) (int, error) {
	if retention <= 0 {
		retention = DefaultRetentionDays * 24 * time.Hour
	}
	cutoff := time.Now().UTC().Add(-retention)

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("usage: read usage dir: %w", err)
	}

	removed := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		day, ok := parseDayFile(e.Name())
		if !ok {
			continue
		}
		if day.Add(24 * time.Hour).Before(cutoff) {
			if err := os.Remove(filepath.Join(s.dir, e.Name())); err != nil && !os.IsNotExist(err) {
				return removed, fmt.Errorf("usage: prune %s: %w", e.Name(), err)
			}
			removed++
		}
	}
	return removed, nil
}

func parseDayFile(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, filePrefix) || !strings.HasSuffix(name, fileSuffix) {
		return time.Time{}, false
	}
	dayStr := strings.TrimSuffix(strings.TrimPrefix(name, filePrefix), fileSuffix)
	day, err := time.Parse(dayLayout, dayStr)
	if err != nil {
		return time.Time{}, false
	}
	return day.UTC(), true
}

func truncateToDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// homeDir mirrors pkg/statusfile's homeDir: os.UserHomeDir (respects a
// sandboxed HOME, e.g. in tests and the benchmark harness) falling back to
// the OS user database.
func homeDir() (string, error) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home, nil
	}
	usr, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("usage: get user home dir: %w", err)
	}
	return usr.HomeDir, nil
}
