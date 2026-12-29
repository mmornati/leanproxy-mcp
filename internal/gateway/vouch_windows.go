//go:build windows

package gateway

import (
	"io/fs"
	"os"
)

// ownedOnlyByUs: the status directory is under the user's profile, which
// other accounts cannot write by default; there is no uid to compare.
func ownedOnlyByUs(fs.FileInfo) bool { return true }

func ownLiveProcess(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = p.Release()
	return true
}
