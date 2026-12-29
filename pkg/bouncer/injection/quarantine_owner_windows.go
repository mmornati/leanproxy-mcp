//go:build windows

package injection

import "os"

// ownedByCurrentUser: on Windows the temporary directory is the user's own
// (%LOCALAPPDATA%\Temp), not a shared one.
func ownedByCurrentUser(os.FileInfo) bool { return true }
