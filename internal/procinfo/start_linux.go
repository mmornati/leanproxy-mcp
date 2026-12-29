//go:build linux

package procinfo

import (
	"bytes"
	"os"
	"strconv"
)

// Supported reports whether StartToken works on this platform.
func Supported() bool { return true }

// startToken is field 22 of /proc/<pid>/stat: the process's start time in
// clock ticks since boot, prefixed with the boot id so a token never
// matches across a reboot.
func startToken(pid int) (string, bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat") // #nosec G304 -- a fixed /proc path built from an integer
	if err != nil {
		return "", false
	}
	// The second field (comm) is in parentheses and may itself contain
	// spaces and parentheses: fields are counted after the last ')'.
	i := bytes.LastIndexByte(data, ')')
	if i < 0 {
		return "", false
	}
	fields := bytes.Fields(data[i+1:])
	// fields[0] is field 3 (state); starttime is field 22.
	const startTimeIndex = 22 - 3
	if len(fields) <= startTimeIndex {
		return "", false
	}
	boot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return string(bytes.TrimSpace(boot)) + ":" + string(fields[startTimeIndex]), true
}
