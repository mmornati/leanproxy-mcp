//go:build darwin

package procinfo

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// Supported reports whether StartToken works on this platform.
func Supported() bool { return true }

// startToken is the process's start time from the kernel's process table
// (kern.proc.pid.<pid>), to the microsecond.
func startToken(pid int) (string, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp == nil || int(kp.Proc.P_pid) != pid {
		return "", false
	}
	tv := kp.Proc.P_starttime
	if tv.Sec == 0 && tv.Usec == 0 {
		return "", false
	}
	return strconv.FormatInt(tv.Sec, 10) + "." + strconv.FormatInt(int64(tv.Usec), 10), true
}
