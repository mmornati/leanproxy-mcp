package logx

import (
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

// DefaultMaxLogBytes is the size at which a log file is rotated.
const DefaultMaxLogBytes = 20 << 20

// rotateCheckBytes is how many bytes are written between two size checks.
const rotateCheckBytes = 256 << 10

// rotateCheckInterval is the longest a writer goes without checking that
// its file is still the one at the path: a process that logs little must
// not keep writing to a file another process rotated away (and that the
// next rotation deletes).
const rotateCheckInterval = 5 * time.Second

// rotateLockStale is the age past which a rotation lock is taken to have
// been left by a process that died holding it. A rotation is one stat and
// one rename.
const rotateLockStale = 10 * time.Second

// RotatingFile is an append-only log file that never grows past about
// maxBytes: when it does, it is renamed to "<path>.1" (replacing the
// previous one) and a new file is started. So a log takes at most about
// twice maxBytes on disk, however long the process runs.
//
// Several processes may log to the same path (one `server run --stdio`
// per MCP client): each notices when another rotated the file and
// follows it to the new one.
type RotatingFile struct {
	path     string
	maxBytes int64

	mu         sync.Mutex
	f          *os.File
	sinceCheck int64
	lastCheck  time.Time
}

// OpenRotating opens (creating if needed, mode 0600) the log file at path.
// A non-positive maxBytes means DefaultMaxLogBytes.
func OpenRotating(path string, maxBytes int64) (*RotatingFile, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxLogBytes
	}
	r := &RotatingFile{path: path, maxBytes: maxBytes}
	if err := r.open(); err != nil {
		return nil, err
	}
	// Rotate at once a file that is already too big (a log left by an
	// earlier version that never rotated).
	r.check()
	return r, nil
}

func (r *RotatingFile) open() error {
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304 -- log file path from a CLI flag
	if err != nil {
		return err
	}
	if r.f != nil {
		_ = r.f.Close()
	}
	r.f = f
	return nil
}

// check rotates the file when it is too big, or reopens the path when
// another process rotated it. Errors are ignored: logging keeps going to
// the file already open.
func (r *RotatingFile) check() {
	r.sinceCheck = 0
	r.lastCheck = time.Now()
	current, big := r.inspect()
	if !current {
		// Rotated (or removed) by someone else: follow the path.
		_ = r.open()
		return
	}
	if !big {
		return
	}
	r.rotate()
}

// rotate renames the file to "<path>.1" and starts a new one, unless
// another process got there first.
//
// Two processes that both find the file too big must not both rename it:
// the second would move the file the first just started over the full
// one, losing a whole log. Only the holder of the lock rotates, and only
// after looking again; the others carry on and find out at their next
// check that the file was rotated.
func (r *RotatingFile) rotate() {
	unlock, ok := r.lockRotation()
	if !ok {
		return
	}
	defer unlock()
	current, big := r.inspect()
	if current && big {
		if err := os.Rename(r.path, r.path+".1"); err != nil {
			return
		}
	}
	if !current || big {
		_ = r.open()
	}
}

// inspect reports whether the open file is still the one at the path, and
// whether it reached maxBytes.
func (r *RotatingFile) inspect() (current, big bool) {
	mine, err := r.f.Stat()
	if err != nil {
		return true, false // nothing to go by: keep writing
	}
	onDisk, err := os.Stat(r.path)
	if err != nil || !os.SameFile(mine, onDisk) {
		return false, false
	}
	return true, mine.Size() >= r.maxBytes
}

// lockRotation takes the rotation lock, a "<path>.lock" file created
// exclusively (this works on every platform and file system the log may be
// on). It does not wait: ok is false when another process holds it. A lock
// older than rotateLockStale was left by a process that died and is
// replaced.
func (r *RotatingFile) lockRotation() (unlock func(), ok bool) {
	lock := r.path + ".lock"
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- next to the log file, whose path comes from a CLI flag
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lock) }, true
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, false
		}
		info, statErr := os.Stat(lock)
		if statErr != nil || time.Since(info.ModTime()) < rotateLockStale {
			return nil, false
		}
		_ = os.Remove(lock)
	}
	return nil, false
}

// Write appends p to the log file.
func (r *RotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sinceCheck >= rotateCheckBytes || time.Since(r.lastCheck) >= rotateCheckInterval {
		r.check()
	}
	n, err := r.f.Write(p)
	r.sinceCheck += int64(n)
	return n, err
}

// Close closes the file.
func (r *RotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.f.Close()
}

// DefaultMaxStderrBytes is the size past which CapAppendFile cuts a
// captured stderr file.
const DefaultMaxStderrBytes = 5 << 20

// CapAppendFile bounds a file that f, an open descriptor of it, is appended
// to and that cannot be rotated by renaming, because whoever opened it (a
// parent process that redirected this process's stderr there) is not the
// one writing: when the file at path is the one behind f and is larger than
// maxBytes, its last maxBytes are copied to "<path>.1" and it is emptied.
// Writers in append mode simply continue at its new end.
//
// It reports whether the file was cut. A path that is not the file behind
// f is left alone.
func CapAppendFile(f *os.File, path string, maxBytes int64) (bool, error) {
	if f == nil || path == "" {
		return false, nil
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxStderrBytes
	}
	mine, err := f.Stat()
	if err != nil {
		return false, err
	}
	onDisk, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !os.SameFile(mine, onDisk) || !onDisk.Mode().IsRegular() || onDisk.Size() <= maxBytes {
		return false, nil
	}
	src, err := os.Open(path) // #nosec G304 -- the process's own stderr file
	if err != nil {
		return false, err
	}
	defer src.Close()
	if _, err := src.Seek(onDisk.Size()-maxBytes, io.SeekStart); err != nil {
		return false, err
	}
	dst, err := os.OpenFile(path+".1", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- next to the process's own stderr file
	if err != nil {
		return false, err
	}
	_, copyErr := io.Copy(dst, io.LimitReader(src, maxBytes))
	if closeErr := dst.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return false, copyErr
	}
	if err := os.Truncate(path, 0); err != nil {
		return false, err
	}
	return true, nil
}
