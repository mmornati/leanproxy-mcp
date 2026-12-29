package injection

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Retention of the quarantine directory. A quarantined payload is evidence
// for whoever looks into a detection: diagnostic data, not an audit trail.
// Nothing reads the files back, and nothing used to remove them, so a
// server that keeps triggering the detector (or an attacker who wants the
// disk full) grew the directory without bound, one file per payload, each
// as large as the payload.
const (
	// QuarantineMaxAge is how long a quarantined payload is kept.
	QuarantineMaxAge = 30 * 24 * time.Hour
	// QuarantineMaxBytes caps the directory's size and QuarantineMaxFiles
	// its number of entries; the oldest files go first.
	QuarantineMaxBytes int64 = 100 << 20
	QuarantineMaxFiles       = 10000
	// QuarantineMaxPayloadBytes caps the payload stored in one file. Of a
	// longer payload the head and the tail are kept (see
	// truncateQuarantinePayload), with the size and SHA-256 of the whole.
	QuarantineMaxPayloadBytes = 256 << 10

	// quarantineTrimPercent is what a sweep trims a directory over a cap
	// down to, in percent of that cap: the next sweeps then have nothing
	// to remove for a while, instead of one file per write.
	quarantineTrimPercent = 80
	// quarantineTailBytes is the part of QuarantineMaxPayloadBytes given
	// to the end of a truncated payload; the rest goes to its start.
	quarantineTailBytes = 64 << 10
	// quarantineSweepInterval is the longest a directory goes without
	// its age limit being applied while files are written to it.
	quarantineSweepInterval = time.Hour
)

// quarantineEntry is the content of one quarantine file. The fields other
// than ID, RiskScore, Payload and Matches were added with the retention;
// older files lack them.
type quarantineEntry struct {
	ID               string  `json:"id"`
	CreatedAt        string  `json:"created_at,omitempty"`
	RiskScore        int     `json:"risk_score"`
	Payload          string  `json:"payload"`
	PayloadTruncated bool    `json:"payload_truncated,omitempty"`
	PayloadBytes     int     `json:"payload_bytes,omitempty"`
	PayloadSHA256    string  `json:"payload_sha256,omitempty"`
	Matches          []Match `json:"matches"`
}

// truncateQuarantinePayload returns payload as stored: whole up to
// QuarantineMaxPayloadBytes, else its head and its tail (cut on rune
// boundaries) around a marker saying how much is missing.
func truncateQuarantinePayload(payload string) (string, bool) {
	if len(payload) <= QuarantineMaxPayloadBytes {
		return payload, false
	}
	head := QuarantineMaxPayloadBytes - quarantineTailBytes
	for head > 0 && !utf8.RuneStart(payload[head]) {
		head--
	}
	tail := len(payload) - quarantineTailBytes
	for tail < len(payload) && !utf8.RuneStart(payload[tail]) {
		tail++
	}
	marker := fmt.Sprintf("\n[LeanProxy: %d bytes omitted here, see payload_bytes and payload_sha256]\n", tail-head)
	return payload[:head] + marker + payload[tail:], true
}

// quarantineDirState is what this process knows about one quarantine
// directory: roughly what it holds, when it was last swept, and whether a
// sweep is already asked for.
type quarantineDirState struct {
	mu        sync.Mutex
	started   bool
	pending   bool
	bytes     int64
	files     int
	lastSweep time.Time
}

var (
	quarantineDirs sync.Map // directory -> *quarantineDirState

	quarantineSweeperOnce sync.Once
	quarantineSweeps      = make(chan string, 16)
)

func quarantineState(dir string) *quarantineDirState {
	st, _ := quarantineDirs.LoadOrStore(dir, &quarantineDirState{})
	return st.(*quarantineDirState)
}

// requestQuarantineSweep asks the sweeper goroutine (one for the process)
// to sweep dir. It never blocks and never sweeps itself: it is called
// while a message is being handled. A directory already waiting for its
// sweep is not queued twice.
func requestQuarantineSweep(dir string) {
	if dir == "" {
		return
	}
	st := quarantineState(dir)
	st.mu.Lock()
	if st.pending {
		st.mu.Unlock()
		return
	}
	st.pending = true
	st.mu.Unlock()
	quarantineSweeperOnce.Do(func() {
		go func() {
			for d := range quarantineSweeps {
				sweepQuarantine(d, time.Now())
			}
		}()
	})
	select {
	case quarantineSweeps <- dir:
	default:
		// The sweeper is far behind; this directory is asked for again at
		// its next write.
		st.mu.Lock()
		st.pending = false
		st.mu.Unlock()
	}
}

// startQuarantineRetention has dir swept once per process, the first time
// a dispatcher is created for it: what a previous run left is trimmed even
// if this one never quarantines anything.
func startQuarantineRetention(dir string) {
	if dir == "" {
		return
	}
	st := quarantineState(dir)
	st.mu.Lock()
	first := !st.started
	st.started = true
	st.mu.Unlock()
	if first {
		requestQuarantineSweep(dir)
	}
}

// noteQuarantineWrite accounts for a file just written to dir and asks for
// a sweep when the directory may be over a cap, or was not swept for
// quarantineSweepInterval.
func noteQuarantineWrite(dir string, size int64) {
	st := quarantineState(dir)
	st.mu.Lock()
	st.bytes += size
	st.files++
	due := st.bytes > QuarantineMaxBytes || st.files > QuarantineMaxFiles || time.Since(st.lastSweep) > quarantineSweepInterval
	st.mu.Unlock()
	if due {
		requestQuarantineSweep(dir)
	}
}

// sweepQuarantine removes from dir the quarantine files older than
// QuarantineMaxAge; then, when what is left is over QuarantineMaxBytes or
// QuarantineMaxFiles, the oldest ones until it is down to
// quarantineTrimPercent of both. It returns how many files went for their
// age and how many before it.
//
// Whatever the directory, the only things it ever removes are regular
// files named like the ones the dispatcher writes ("<uuid>.json"): not a
// symlink, not a directory, not another program's file that happens to be
// there.
func sweepQuarantine(dir string, now time.Time) (aged, early int) {
	st := quarantineState(dir)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.pending = false
	st.lastSweep = now

	entries, err := os.ReadDir(dir)
	if err != nil {
		st.bytes, st.files = 0, 0
		return 0, 0
	}
	type file struct {
		path string
		mod  time.Time
		size int64
	}
	files := make([]file, 0, len(entries))
	var total int64
	for _, e := range entries {
		if !isQuarantineFileName(e.Name()) {
			continue
		}
		// Info does not follow a symlink.
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if now.Sub(info.ModTime()) > QuarantineMaxAge {
			if os.Remove(path) == nil {
				aged++
			}
			continue
		}
		files = append(files, file{path, info.ModTime(), info.Size()})
		total += info.Size()
	}
	count := len(files)
	if total > QuarantineMaxBytes || count > QuarantineMaxFiles {
		bytesTarget := QuarantineMaxBytes / 100 * quarantineTrimPercent
		filesTarget := QuarantineMaxFiles * quarantineTrimPercent / 100
		sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
		for _, f := range files {
			if total <= bytesTarget && count <= filesTarget {
				break
			}
			if os.Remove(f.path) == nil {
				early++
				total -= f.size
				count--
			}
		}
	}
	st.bytes, st.files = total, count
	if early > 0 {
		slog.Warn("injection: quarantine directory over its limit, oldest entries dropped before their age limit",
			"path", dir, "dropped", early, "kept", count, "kept_bytes", total,
			"max_bytes", QuarantineMaxBytes, "max_entries", QuarantineMaxFiles, "max_age", QuarantineMaxAge.String())
	}
	if aged > 0 {
		slog.Info("injection: expired quarantine entries removed", "path", dir, "removed", aged, "max_age", QuarantineMaxAge.String())
	}
	return aged, early
}

// isQuarantineFileName reports whether name is "<uuid>.json".
func isQuarantineFileName(name string) bool {
	id, ok := strings.CutSuffix(name, ".json")
	if !ok || len(id) != 36 {
		return false
	}
	for i, c := range id {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}
