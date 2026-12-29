//go:build !windows

package injection

import (
	"os"
	"syscall"
)

// ownedByCurrentUser reports whether the file described by info belongs to
// the user this process runs as.
func ownedByCurrentUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
