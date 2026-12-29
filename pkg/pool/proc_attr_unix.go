//go:build !windows && !linux

package pool

import (
	"os/exec"
	"syscall"
)

// configureProcAttr puts the child in its own process group so that stop
// can signal the whole tree (npx/uvx/docker wrappers and whatever they
// spawned), not just the direct child. Children left behind by a proxy
// that died without stopping them are cleaned up by the next one
// (SweepOrphans).
func configureProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
