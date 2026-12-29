//go:build codemode

package codemode

import (
	"context"
	"testing"
)

// A platform that lacks a kernel limit says so at startup, and only then.
func TestLimitsWarningMatchesThePlatform(t *testing.T) {
	if w := LimitsWarning(); (w == "") != HardLimits {
		t.Errorf("HardLimits is %v but the warning is %q", HardLimits, w)
	}
	if HardLimits != (kernelMemoryLimit && kernelCPUKill) {
		t.Errorf("HardLimits %v, memory %v, CPU kill %v", HardLimits, kernelMemoryLimit, kernelCPUKill)
	}
}

// The worker's own hard stops are classified like the kernel's.
func TestDeathKindOfWorkerHardStops(t *testing.T) {
	if k := deathKind(context.Background(), nil, hardStopCPU+"\n"); k != KindCPU {
		t.Errorf("CPU hard stop: %s", k)
	}
	if k := deathKind(context.Background(), nil, hardStopMemory+"\n"); k != KindMemory {
		t.Errorf("memory hard stop: %s", k)
	}
}
