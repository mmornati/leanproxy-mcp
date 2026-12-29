//go:build !windows

package gateway

import (
	"io/fs"
	"os"
	"syscall"
)

// ownedOnlyByUs reports whether the file belongs to the current user and
// nobody else may write it.
func ownedOnlyByUs(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && info.Mode().Perm()&0o022 == 0
}

// ownLiveProcess reports whether pid is a running process of the current
// user: one it can signal. EPERM means the pid exists but is someone
// else's.
func ownLiveProcess(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}
