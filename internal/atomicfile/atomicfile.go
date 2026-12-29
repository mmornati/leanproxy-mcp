// Package atomicfile replaces small private files (0600) in one step.
package atomicfile

import (
	"os"
	"path/filepath"
)

// Write replaces path with data, or creates it. A reader sees the previous
// content or the new one, never a part, also after a crash: the data is
// written to a temporary file of the same directory, synced, and renamed
// over path. On error path is unchanged and no temporary file is left.
func Write(path string, data []byte) error {
	tmp, err := WriteTemp(path, data)
	if err != nil {
		return err
	}
	return Commit(tmp, path)
}

// WriteTemp is the first half of Write, for a caller that checks the file
// before it replaces path: it returns the name of the synced temporary
// file, to be given to Commit or removed.
func WriteTemp(path string, data []byte) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp") // created 0600
	if err != nil {
		return "", err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(0o600)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// Commit renames the temporary file tmp over path, or removes it when that
// fails.
func Commit(tmp, path string) error {
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// Best effort: makes the rename itself survive a power loss.
	if d, err := os.Open(filepath.Dir(path)); err == nil { // #nosec G304 -- directory of the caller's own file
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
