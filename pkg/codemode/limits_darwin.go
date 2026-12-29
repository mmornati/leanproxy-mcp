//go:build codemode && darwin

package codemode

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// HardLimits reports whether this platform enforces every kernel-level
// limit on the sandbox process. macOS enforces some of them (see
// applyOSLimits), not the memory limit.
const HardLimits = false

const (
	// kernelMemoryLimit: macOS refuses RLIMIT_AS, RLIMIT_DATA and
	// RLIMIT_RSS (EINVAL), so the worker's heap watchdog is the limit.
	kernelMemoryLimit = false
	// kernelCPUKill: macOS sends SIGXCPU at the soft limit but does not
	// kill at the hard limit; the worker ends itself instead.
	kernelCPUKill = false
)

// LimitsWarning says which hard limits this platform lacks ("" when it
// has them all), for the startup log.
func LimitsWarning() string {
	return "code mode: macOS has no kernel memory limit for the sandbox process (RLIMIT_AS is not supported). " +
		"Memory is bounded by the sandbox's own watchdog, which ends the process once its heap is far beyond the limit but cannot stop a single huge allocation before it happens. " +
		"CPU time, file size and open files are limited by the kernel. Run code mode on Linux for a kernel-enforced memory limit."
}

// applyOSLimits sets what macOS enforces (measured on darwin/arm64):
//
//   - RLIMIT_CPU: SIGXCPU at the soft limit (the worker interrupts the
//     program, and ends the process a moment later if it still runs: the
//     hard limit does not kill here);
//   - RLIMIT_FSIZE 0 and RLIMIT_CORE 0: no file can be written, no core
//     dump left behind;
//   - RLIMIT_NOFILE: no file descriptors beyond the few already open.
//
// RLIMIT_AS, RLIMIT_DATA and RLIMIT_RSS are refused by the kernel: see
// kernelMemoryLimit.
func applyOSLimits(l Limits) error {
	cpu := uint64(l.CPUTime.Seconds())
	if cpu < 1 {
		cpu = 1
	}
	for _, r := range []struct {
		name     string
		resource int
		cur, max uint64
	}{
		{"RLIMIT_CPU", syscall.RLIMIT_CPU, cpu, cpu + 1},
		{"RLIMIT_FSIZE", syscall.RLIMIT_FSIZE, 0, 0},
		{"RLIMIT_CORE", syscall.RLIMIT_CORE, 0, 0},
		{"RLIMIT_NOFILE", syscall.RLIMIT_NOFILE, maxOpenFiles, maxOpenFiles},
	} {
		if err := syscall.Setrlimit(r.resource, &syscall.Rlimit{Cur: r.cur, Max: r.max}); err != nil {
			return fmt.Errorf("%s: %w", r.name, err)
		}
	}
	return nil
}

// maxOpenFiles is RLIMIT_NOFILE: stdin, stdout, stderr and the Go
// runtime's own descriptors.
const maxOpenFiles = 16

// notifyCPULimit delivers the SIGXCPU of the CPU soft limit to c.
func notifyCPULimit(c chan<- os.Signal) { signal.Notify(c, syscall.SIGXCPU) }

// sysProcAttr puts the sandbox in its own process group.
func sysProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

func workerExecutable() (string, error) { return os.Executable() }
