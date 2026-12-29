package usage

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// compactGrace is how long after a UTC day ended its file is left alone.
// Every writer appends to the file of the day its record was stamped with
// at the moment of the append (Store.Append), so a closed day's file stops
// growing within moments of midnight; the grace keeps a compaction far
// away from that last append, whatever version of the proxy made it.
const compactGrace = time.Hour

// maintenanceLockStale is the age after which a maintenance lock is taken
// to belong to a process that died holding it.
const maintenanceLockStale = time.Hour

const (
	maintenanceLockName = "maintenance.lock"
	compactTmpSuffix    = ".compact.tmp"
)

// MaintenanceResult is what one Maintain pass did.
type MaintenanceResult struct {
	// Pruned is the number of day files removed for being older than the
	// retention.
	Pruned int
	// Compacted is the number of closed day files rewritten, DroppedRecords
	// the records removed from them and ReclaimedBytes the size given back.
	Compacted      int
	DroppedRecords int64
	ReclaimedBytes int64
	// Skipped is true when another process was already maintaining the
	// store: nothing was done.
	Skipped bool
}

// Maintain prunes the day files older than retention and compacts the
// closed ones (see Compact). A long-running proxy calls it at start and
// then periodically. Only one process maintains a store at a time: a call
// made while another one holds the store's maintenance lock returns
// Skipped.
func (s *Store) Maintain(retention time.Duration) (MaintenanceResult, error) {
	release, ok := s.lockMaintenance()
	if !ok {
		return MaintenanceResult{Skipped: true}, nil
	}
	defer release()

	var res MaintenanceResult
	s.removeStaleTemps()
	pruned, err := s.Prune(retention)
	res.Pruned = pruned
	if err != nil {
		return res, err
	}
	c, err := s.Compact(time.Now())
	res.Compacted, res.DroppedRecords, res.ReclaimedBytes = c.Compacted, c.DroppedRecords, c.ReclaimedBytes
	return res, err
}

// Compact rewrites every day file whose day ended more than compactGrace
// before now, keeping only each session's first and last record of that
// day.
//
// That loses nothing a reader uses. Records are cumulative per session, and
// every reader takes, per session, either its latest record (report,
// LatestPerSession) or its latest record before some instant (the
// dashboard's today / week-to-date baselines, usage.Summarize): for any
// instant outside a closed day, both are that day's last record or a record
// of another day. The first record is kept too, as the session's start.
//
// A rewrite is atomic (temporary file, fsync, rename) and is abandoned when
// the file changed while it was being read, so a reader sees either the old
// file or the new one and an unexpected late append is never lost.
func (s *Store) Compact(now time.Time) (MaintenanceResult, error) {
	var res MaintenanceResult
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return res, fmt.Errorf("usage: read usage dir: %w", err)
	}
	cutoff := now.UTC().Add(-compactGrace)
	var firstErr error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		day, ok := parseDayFile(e.Name())
		if !ok || day.Add(24*time.Hour).After(cutoff) {
			continue
		}
		dropped, reclaimed, err := compactFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if dropped > 0 {
			res.Compacted++
			res.DroppedRecords += dropped
			res.ReclaimedBytes += reclaimed
		}
	}
	return res, firstErr
}

// compactFile rewrites path keeping each session's first and last record.
// It returns how many lines were dropped and how many bytes that freed; a
// file with nothing to drop is left untouched.
func compactFile(path string) (dropped, reclaimed int64, err error) {
	before, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("usage: stat %s: %w", path, err)
	}

	// Pass 1: which lines to keep. Only two line numbers per session are
	// held, whatever the size of the file.
	type span struct {
		firstTS, lastTS     time.Time
		firstLine, lastLine int64
	}
	sessions := map[string]*span{}
	var lines int64
	err = scanFile(path, func(key recordKey, _ []byte) error {
		n := lines
		lines++
		sp, ok := sessions[key.SessionID]
		if !ok {
			sessions[key.SessionID] = &span{firstTS: key.Timestamp, lastTS: key.Timestamp, firstLine: n, lastLine: n}
			return nil
		}
		if key.Timestamp.Before(sp.firstTS) {
			sp.firstTS, sp.firstLine = key.Timestamp, n
		}
		// Strictly after, like the readers: of two records with the same
		// timestamp they use the first.
		if key.Timestamp.After(sp.lastTS) {
			sp.lastTS, sp.lastLine = key.Timestamp, n
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	keep := make(map[int64]struct{}, 2*len(sessions))
	for _, sp := range sessions {
		keep[sp.firstLine] = struct{}{}
		keep[sp.lastLine] = struct{}{}
	}
	if int64(len(keep)) >= lines {
		return 0, 0, nil
	}

	// Pass 2: copy the kept lines, in order, to a temporary file.
	tmp := path + compactTmpSuffix
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600) // #nosec G304 -- next to a usage-<day>.jsonl file of the store's own directory
	if err != nil {
		return 0, 0, fmt.Errorf("usage: create %s: %w", tmp, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = out.Close()
			_ = os.Remove(tmp)
		}
	}()
	w := bufio.NewWriterSize(out, 64*1024)
	var n int64
	err = scanFile(path, func(_ recordKey, line []byte) error {
		_, kept := keep[n]
		n++
		if !kept {
			return nil
		}
		if _, werr := w.Write(line); werr != nil {
			return werr
		}
		return w.WriteByte('\n')
	})
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = out.Sync()
	}
	if err != nil {
		return 0, 0, fmt.Errorf("usage: compact %s: %w", path, err)
	}
	written, err := out.Seek(0, 1)
	if err != nil {
		return 0, 0, fmt.Errorf("usage: compact %s: %w", path, err)
	}
	if err := out.Close(); err != nil {
		return 0, 0, fmt.Errorf("usage: compact %s: %w", path, err)
	}

	// Someone appended to (or replaced) the file meanwhile: leave it, the
	// next pass compacts it.
	after, err := os.Stat(path)
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || n != lines {
		return 0, 0, nil
	}
	if err := os.Rename(tmp, path); err != nil {
		return 0, 0, fmt.Errorf("usage: compact %s: %w", path, err)
	}
	committed = true
	return lines - int64(len(keep)), before.Size() - written, nil
}

// lockMaintenance takes the store's maintenance lock: a file created
// exclusively, removed by release. ok is false when another process holds
// it. A lock older than maintenanceLockStale is taken over.
func (s *Store) lockMaintenance() (release func(), ok bool) {
	path := filepath.Join(s.dir, maintenanceLockName)
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600) // #nosec G304 -- a fixed name in the store's own directory
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
			return func() { _ = os.Remove(path) }, true
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, false
		}
		info, statErr := os.Stat(path)
		if statErr != nil || time.Since(info.ModTime()) < maintenanceLockStale {
			return nil, false
		}
		_ = os.Remove(path)
	}
	return nil, false
}

// removeStaleTemps removes compaction leftovers of a process that died
// between creating its temporary file and renaming it. It runs under the
// maintenance lock, so no live compaction owns one.
func (s *Store) removeStaleTemps() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), compactTmpSuffix) {
			_ = os.Remove(filepath.Join(s.dir, e.Name()))
		}
	}
}
