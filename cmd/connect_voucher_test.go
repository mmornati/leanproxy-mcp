package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mmornati/leanproxy-mcp/pkg/statusfile"
)

func TestGatewayVoucher(t *testing.T) {
	gw := func(url string, auth bool, challenge string, allowed ...string) func() []statusfile.StatusInfo {
		return func() []statusfile.StatusInfo {
			return []statusfile.StatusInfo{
				{PID: 2, HTTP: &statusfile.HTTPFrontendStatus{URL: url, Auth: auth, Challenge: challenge, AllowedHosts: allowed}},
			}
		}
	}
	for _, tc := range []struct {
		name    string
		own     func() []statusfile.StatusInfo
		addr    string
		wantErr string // empty: vouched
	}{
		{"older gateway", gw("http://127.0.0.1:8765/mcp", true, ""), "127.0.0.1:8765", ""},
		{"older gateway, localhost", gw("http://localhost:8765/mcp", true, ""), "[::1]:8765", ""},
		{"older gateway on every address", gw("http://0.0.0.0:8765/mcp", true, ""), "192.168.1.4:8765", ""},
		// The downgrade: the gateway proves itself, what answers does not.
		{"proof on", gw("http://127.0.0.1:8765/mcp", true, challengeOn), "127.0.0.1:8765", "another program is answering"},
		{"proof off, behind a proxy", gw("http://127.0.0.1:8765/mcp", true, challengeOff, "mcp.example.com"), "127.0.0.1:8765", "--http-allowed-hosts"},
		{"proof off, no authentication", gw("http://127.0.0.1:8765/mcp", false, challengeOff), "127.0.0.1:8765", "without authentication"},
		{"proof off, not loopback", gw("http://192.168.1.4:8765/mcp", true, challengeOff), "192.168.1.4:8765", "not a loopback address"},
		{"another port", gw("http://127.0.0.1:8766/mcp", true, ""), "127.0.0.1:8765", "no running LeanProxy gateway of yours is recorded at 127.0.0.1:8765"},
		{"another address", gw("http://127.0.0.2:8765/mcp", true, ""), "127.0.0.1:8765", "no running LeanProxy gateway"},
		{"no gateway", func() []statusfile.StatusInfo { return nil }, "127.0.0.1:8765", "no running LeanProxy gateway"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := gatewayVoucher(tc.own)(context.Background(), tc.addr)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestGatewayWithoutAuth(t *testing.T) {
	all := []statusfile.StatusInfo{
		{PID: 1},
		{PID: 2, HTTP: &statusfile.HTTPFrontendStatus{URL: "http://127.0.0.1:8765/mcp", Auth: false}},
		{PID: 3, HTTP: &statusfile.HTTPFrontendStatus{URL: "http://127.0.0.1:8766/mcp", Auth: true}},
	}
	for endpoint, want := range map[string]bool{
		"http://127.0.0.1:8765/mcp":  true,
		"http://localhost:8765/mcp":  true,
		"http://127.0.0.1:8766/mcp":  false, // authenticated
		"http://127.0.0.1:8767/mcp":  false, // nothing recorded
		"http://10.0.0.1:8765/mcp":   false, // another machine
		"https://127.0.0.1:8765/mcp": false,
	} {
		if got := gatewayWithoutAuth(all, endpoint); got != want {
			t.Errorf("gatewayWithoutAuth(%q) = %v", endpoint, got)
		}
	}
}

// Only a status file of this user, about a live process of this user,
// counts.
func TestOwnGateways(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ownership checks are unix-only")
	}
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "leanproxy", "status")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, pid int, mode os.FileMode) string {
		data, _ := json.Marshal(statusfile.StatusInfo{PID: pid, HTTP: &statusfile.HTTPFrontendStatus{URL: "http://127.0.0.1:8765/mcp", Auth: true}})
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	pids := func() []int {
		var out []int
		for _, g := range ownGateways(home) {
			out = append(out, g.PID)
		}
		return out
	}

	write("instance-ours.json", os.Getpid(), 0o600)
	if got := pids(); len(got) != 1 || got[0] != os.Getpid() {
		t.Fatalf("our own gateway is not listed: %v", got)
	}
	// pid 1 exists but is not ours to signal (EPERM): not our gateway.
	if os.Getuid() != 0 {
		write("instance-init.json", 1, 0o600)
	}
	// A pid that does not exist.
	write("instance-dead.json", 0x3ffffffe, 0o600)
	// A file others can write.
	write("instance-open.json", os.Getpid()+0, 0o666)
	_ = os.Remove(filepath.Join(dir, "instance-ours.json"))
	if got := pids(); len(got) != 0 {
		t.Fatalf("files that prove nothing were accepted: %v", got)
	}
	// A symlink to a valid file is not a status file.
	target := write("elsewhere.txt", os.Getpid(), 0o600)
	if err := os.Symlink(target, filepath.Join(dir, "instance-link.json")); err != nil {
		t.Fatal(err)
	}
	if got := pids(); len(got) != 0 {
		t.Fatalf("a symlink was accepted: %v", got)
	}
	// A status directory others can write proves nothing either.
	write("instance-ours.json", os.Getpid(), 0o600)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if got := pids(); len(got) != 0 {
		t.Fatalf("a directory open to others was accepted: %v", got)
	}
}
