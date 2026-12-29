//go:build windows

package procinfo

import (
	"strconv"
	"syscall"
)

// processQueryLimitedInformation is PROCESS_QUERY_LIMITED_INFORMATION.
const processQueryLimitedInformation = 0x1000

// Supported reports whether StartToken works on this platform.
func Supported() bool { return true }

// startToken is the process's creation time (GetProcessTimes).
func startToken(pid int) (string, bool) {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid)) // #nosec G115 -- pid is positive (checked by StartToken)
	if err != nil {
		return "", false
	}
	defer syscall.CloseHandle(h) //nolint:errcheck // nothing to do about a failed close of a query handle
	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return "", false
	}
	return strconv.FormatInt(creation.Nanoseconds(), 10), true
}
