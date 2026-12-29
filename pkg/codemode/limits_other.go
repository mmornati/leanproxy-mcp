//go:build codemode && !linux && !darwin

package codemode

import (
	"os"
	"syscall"
)

// HardLimits reports whether this platform enforces every kernel-level
// limit on the sandbox process. Here none is set: the memory and CPU
// limits are the worker's own watchdogs (the heap watchdog also ends the
// process when an allocation in native code goes far beyond the limit)
// plus the proxy's wall-clock kill.
const HardLimits = false

const (
	// kernelMemoryLimit: the kernel refuses memory beyond the limit.
	kernelMemoryLimit = false
	// kernelCPUKill: the kernel kills the process at the CPU hard limit.
	kernelCPUKill = false
)

// LimitsWarning says which hard limits this platform lacks ("" when it
// has them all), for the startup log.
func LimitsWarning() string {
	return "code mode: this platform sets no kernel resource limits on the sandbox process. " +
		"CPU time is not limited (only the wall-clock timeout stops a busy program), memory is bounded by the sandbox's own watchdog, " +
		"and file size and open files are not limited. Run code mode on Linux for kernel-enforced limits."
}

func applyOSLimits(Limits) error { return nil }

func notifyCPULimit(chan<- os.Signal) {}

func sysProcAttr() *syscall.SysProcAttr { return nil }

func workerExecutable() (string, error) { return os.Executable() }
