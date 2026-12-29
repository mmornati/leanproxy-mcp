package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/mmornati/leanproxy-mcp/internal/procinfo"
	"github.com/mmornati/leanproxy-mcp/pkg/statusfile"
)

// A status file vouches for a gateway only when the live process with its
// pid is the one that wrote it: the pid of a dead gateway, reused by
// another program of this user, proves nothing. And the files are looked
// for where the gateways write them, LEANPROXY_STATUS_DIR included.
func TestOwnGatewaysChecksTheProcessStartAndTheStatusDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ownership checks are unix-only")
	}
	if !procinfo.Supported() {
		t.Skip("no process start time on this platform")
	}
	token, ok := procinfo.StartToken(os.Getpid())
	if !ok {
		t.Fatal("no start time for this process")
	}
	write := func(dir, start string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(statusfile.StatusInfo{PID: os.Getpid(), ProcStart: start,
			HTTP: &statusfile.HTTPFrontendStatus{URL: "http://127.0.0.1:8765/mcp", Auth: true, Challenge: challengeOn}})
		if err := os.WriteFile(filepath.Join(dir, "proxy-1.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv(statusfile.DirEnv, "")
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "leanproxy", "status")
	write(dir, token)
	got := ownGateways(home)
	if len(got) != 1 || got[0].HTTP.Challenge != challengeOn || got[0].ProcStart != token {
		t.Fatalf("the gateway that wrote the file is not listed with its proof and start time: %+v", got)
	}
	write(dir, "another-process-had-this-pid")
	if got := ownGateways(home); len(got) != 0 {
		t.Fatalf("a file written by another process with the same pid was accepted: %+v", got)
	}
	// A file of a release before the start time was recorded: pid only.
	write(dir, "")
	if got := ownGateways(home); len(got) != 1 {
		t.Fatalf("a file without a start time was rejected: %+v", got)
	}

	// With LEANPROXY_STATUS_DIR the default directory is not looked at.
	custom := filepath.Join(t.TempDir(), "status")
	t.Setenv(statusfile.DirEnv, custom)
	if got := ownGateways(home); len(got) != 0 {
		t.Fatalf("the default directory was read although %s is set: %+v", statusfile.DirEnv, got)
	}
	write(custom, token)
	if got := ownGateways(home); len(got) != 1 {
		t.Fatalf("the gateway recorded under %s is not listed: %+v", statusfile.DirEnv, got)
	}
	if got := ownGateways(""); len(got) != 1 {
		t.Fatalf("%s must be enough without a home directory: %+v", statusfile.DirEnv, got)
	}
}
