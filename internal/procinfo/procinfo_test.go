package procinfo

import (
	"os"
	"os/exec"
	"runtime"
	"testing"
)

func TestStartTokenIdentifiesAProcess(t *testing.T) {
	if !Supported() {
		t.Skip("no process start time on " + runtime.GOOS)
	}
	self, ok := StartToken(os.Getpid())
	if !ok || self == "" {
		t.Fatalf("StartToken(self) = %q, %v", self, ok)
	}
	if again, _ := StartToken(os.Getpid()); again != self {
		t.Errorf("StartToken(self) is not stable: %q then %q", self, again)
	}
	if same, unknown := Same(os.Getpid(), self); !same || unknown {
		t.Errorf("Same(self, own token) = %v, unknown %v", same, unknown)
	}
	if same, unknown := Same(os.Getpid(), self+"0"); same || unknown {
		t.Errorf("Same(self, another token) = %v, unknown %v", same, unknown)
	}
	if _, unknown := Same(os.Getpid(), ""); !unknown {
		t.Error("Same with no token must be unknown")
	}

	if runtime.GOOS == "windows" {
		return
	}
	// A process that exited has no token, so its pid no longer matches.
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Skip("cannot start sleep: ", err)
	}
	pid := cmd.Process.Pid
	child, ok := StartToken(pid)
	if !ok || child == "" {
		t.Errorf("StartToken(child) = %q, %v", child, ok)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if same, unknown := Same(pid, child); same || unknown {
		t.Errorf("Same(dead child) = %v, unknown %v", same, unknown)
	}
	if _, ok := StartToken(-1); ok {
		t.Error("StartToken(-1) must fail")
	}
}
