//go:build !windows

package cmd

import (
	"errors"
	"os"
	"syscall"
)

// lockGatewayStart takes the gateway start lock: an flock(2) on the lock
// file. It returns a nil release when another process holds it.
//
// The kernel owns the lock, not the file's existence or age: it is
// released when its holder exits, however it exits, so a `connect` that
// dies while starting the gateway blocks nobody, and no process ever has
// to decide that a lock is stale and take it over (two could decide so at
// once and both start a gateway).
//
// The file is removed on release, while the lock is still held. A process
// that opened it just before then holds a lock on a file that is no longer
// at the path: it notices (the path names another file, or none) and
// starts over.
func lockGatewayStart(path string) (release func(), err error) {
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- a fixed name under the user's own config directory
		if err != nil {
			return nil, err
		}
		if err := flockNonBlocking(f); err != nil {
			_ = f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, nil
			}
			return nil, err
		}
		held, statErr := f.Stat()
		current, pathErr := os.Stat(path)
		if statErr == nil && pathErr == nil && os.SameFile(held, current) {
			return func() {
				_ = os.Remove(path)
				_ = f.Close() // releases the lock
			}, nil
		}
		// The previous holder removed the file between our open and our
		// lock: this lock guards nothing.
		_ = f.Close()
	}
}

func flockNonBlocking(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) // #nosec G115 -- a file descriptor fits an int
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
