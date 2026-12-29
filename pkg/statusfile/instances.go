package statusfile

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mmornati/leanproxy-mcp/internal/procinfo"
)

// Each running proxy writes its own status file, proxy-<pid>.json. Before,
// every process wrote the same current.json: with one `server run --stdio`
// per IDE session, the file showed whichever process wrote last.

const (
	instancePrefix = "proxy-"
	legacyFile     = "current.json"
)

func instanceFileName(pid int) string {
	return fmt.Sprintf("%s%d.json", instancePrefix, pid)
}

func statusDirPath() (string, error) { return Dir() }

// writerAlive reports whether the process that wrote info still runs: its
// pid exists and, when the file recorded the process's start time and this
// platform can read one, it is still that same process (not another one
// that was given the pid since).
func writerAlive(info StatusInfo) bool {
	if !processAlive(info.PID) {
		return false
	}
	same, unknown := procinfo.Same(info.PID, info.ProcStart)
	return same || unknown
}

// ReadAllStatus returns the status of every proxy process running for this
// user, the shared HTTP gateway first, then the most recently started. The
// file of a process that no longer exists (it crashed, or was killed
// without a chance to clean up) is skipped and removed.
func ReadAllStatus() ([]StatusInfo, error) {
	dir, err := statusDirPath()
	if err != nil {
		return nil, err
	}
	return readAllStatusIn(dir)
}

func readAllStatusIn(dir string) ([]StatusInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("statusfile: read status dir: %w", err)
	}
	out := make([]StatusInfo, 0, len(entries))
	seen := make(map[int]bool)
	for _, entry := range entries {
		name := entry.Name()
		removeStaleTemp(dir, entry)
		isInstance := strings.HasPrefix(name, instancePrefix) && strings.HasSuffix(name, ".json")
		if entry.IsDir() || (!isInstance && name != legacyFile) {
			continue
		}
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path) // #nosec G304 -- a file of the user's own status directory
		if err != nil {
			continue
		}
		var info StatusInfo
		if json.Unmarshal(data, &info) != nil || info.PID <= 0 {
			continue
		}
		if !writerAlive(info) {
			if isInstance {
				_ = os.Remove(path)
			}
			continue
		}
		// A legacy current.json and an instance file may describe the
		// same process during an upgrade.
		if seen[info.PID] {
			continue
		}
		seen[info.PID] = true
		out = append(out, info)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.SliceStable(out, func(i, j int) bool {
		if (out[i].HTTP != nil) != (out[j].HTTP != nil) {
			return out[i].HTTP != nil
		}
		return out[i].StartedAt.After(out[j].StartedAt)
	})
	return out, nil
}

// staleTempAge is how old a status file's temporary file must be to be
// taken for a leftover: a live writer renames its own within milliseconds.
const staleTempAge = time.Minute

// removeStaleTemp removes the temporary file of a writer that died between
// writing it and renaming it (see writeFileAtomic).
func removeStaleTemp(dir string, entry os.DirEntry) {
	name := entry.Name()
	if entry.IsDir() || !strings.HasPrefix(name, instancePrefix) || !strings.HasSuffix(name, ".tmp") {
		return
	}
	if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > staleTempAge {
		_ = os.Remove(filepath.Join(dir, name))
	}
}
