package injection

import (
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
// for whoever looks into a detection; nothing reads the files back, and
// nothing used to remove them, so a server that keeps triggering the
// detector (or an attacker who wants the disk full) grew the directory
// without bound, one file per payload, each as large as the payload.
const (
	// QuarantineMaxAge is how long a quarantined payload is kept.
	QuarantineMaxAge = 30 * 24 * time.Hour
	// QuarantineMaxBytes caps the directory; the oldest files go first.
	QuarantineMaxBytes int64 = 100 << 20
	// QuarantineMaxPayloadBytes caps the payload stored in one file. A
	// longer payload is cut there, and the file records the size and the
	// SHA-256 of the whole.
	QuarantineMaxPayloadBytes = 256 << 10

	// quarantineTruncationMarker ends a payload that was cut.
	quarantineTruncationMarker = "\n[LeanProxy: payload truncated, see payload_bytes and payload_sha256]"
	// quarantineSweepInterval is the longest a directory goes without
	// its age limit being applied while files are written to it.
	quarantineSweepInterval = time.Hour
)

// quarantineEntry is the content of one quarantine file. The fields after
// Matches were added with the retention; older files lack them.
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

// truncateQuarantinePayload cuts payload to QuarantineMaxPayloadBytes (on a
// rune boundary) and appends the marker.
func truncateQuarantinePayload(payload string) (string, bool) {
	if len(payload) <= QuarantineMaxPayloadBytes {
		return payload, false
	}
	cut := QuarantineMaxPayloadBytes
	for cut > 0 && !utf8.RuneStart(payload[cut]) {
		cut--
	}
	return payload[:cut] + quarantineTruncationMarker, true
}

// quarantineDirState is what this process knows about one quarantine
// directory: roughly how much it holds, and when it was last swept.
type quarantineDirState struct {
	mu        sync.Mutex
	started   bool
	bytes     int64
	lastSweep time.Time
}

var quarantineDirs sync.Map // directory -> *quarantineDirState

func quarantineState(dir string) *quarantineDirState {
	st, _ := quarantineDirs.LoadOrStore(dir, &quarantineDirState{})
	return st.(*quarantineDirState)
}

// startQuarantineRetention applies the limits to dir once per process, in
// the background, the first time a dispatcher is created for it: what a
// previous run left is trimmed even if this one never quarantines anything.
func startQuarantineRetention(dir string) {
	st := quarantineState(dir)
	st.mu.Lock()
	first := !st.started
	st.started = true
	st.mu.Unlock()
	if first {
		go sweepQuarantine(dir, time.Now())
	}
}

// noteQuarantineWrite accounts for a file just written to dir and sweeps
// the directory when it may be over its size limit, or was not swept for
// quarantineSweepInterval.
func noteQuarantineWrite(dir string, size int64) {
	st := quarantineState(dir)
	st.mu.Lock()
	st.bytes += size
	due := st.bytes > QuarantineMaxBytes || time.Since(st.lastSweep) > quarantineSweepInterval
	st.mu.Unlock()
	if due {
		sweepQuarantine(dir, time.Now())
	}
}

// sweepQuarantine removes from dir the quarantine files older than
// QuarantineMaxAge, then the oldest ones until the rest fits in
// QuarantineMaxBytes. Only files named like the ones the dispatcher writes
// (<uuid>.json) are ever looked at.
func sweepQuarantine(dir string, now time.Time) (removed int) {
	st := quarantineState(dir)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.lastSweep = now

	entries, err := os.ReadDir(dir)
	if err != nil {
		st.bytes = 0
		return 0
	}
	type file struct {
		path string
		mod  time.Time
		size int64
	}
	var files []file
	var total int64
	for _, e := range entries {
		if !isQuarantineFileName(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if now.Sub(info.ModTime()) > QuarantineMaxAge {
			if os.Remove(path) == nil {
				removed++
			}
			continue
		}
		files = append(files, file{path, info.ModTime(), info.Size()})
		total += info.Size()
	}
	if total > QuarantineMaxBytes {
		sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
		for _, f := range files {
			if total <= QuarantineMaxBytes {
				break
			}
			if os.Remove(f.path) == nil {
				removed++
				total -= f.size
			}
		}
	}
	st.bytes = total
	if removed > 0 {
		slog.Info("injection: old quarantine files removed", "path", dir, "removed", removed, "kept_bytes", total,
			"max_age", QuarantineMaxAge.String(), "max_bytes", QuarantineMaxBytes)
	}
	return removed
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
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
	}
	return true
}
