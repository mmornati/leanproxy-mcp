//go:build linux

package pool

import (
	"os/exec"
	"syscall"
)

// configureProcAttr puts the child in its own process group so that stop
// can signal the whole tree (npx/uvx/docker wrappers and whatever they
// spawned), not just the direct child.
//
// On Linux the child is also sent SIGTERM when the proxy dies without
// stopping it (SIGKILL, a crash): no upstream server outlives a dead
// proxy. SIGTERM rather than SIGKILL so a wrapper can pass it on to what it
// started. The kernel ties this to the thread that forked the child; the
// Go runtime does not end its threads in this program (nothing calls
// runtime.LockOSThread), and should one end anyway the child is merely
// restarted through the usual crash path. Other platforms have no
// equivalent: there the startup sweep (SweepOrphans) cleans up instead.
func configureProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
}
