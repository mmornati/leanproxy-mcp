//go:build !windows

package cmd

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// These tests start the real binary as a gateway (`server run --http`) in
// a sandbox of its own: a temporary HOME, status, usage, tool cache and pin
// locations, and free loopback ports. They never touch the developer's own
// gateway or files.

var (
	gatewayBinOnce sync.Once
	gatewayBinPath string
	gatewayBinErr  error
)

func gatewayBinary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the binary")
	}
	gatewayBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "leanproxy-gateway-test-")
		if err != nil {
			gatewayBinErr = err
			return
		}
		gatewayBinPath = filepath.Join(dir, "leanproxy-mcp")
		cmd := exec.Command("go", "build", "-o", gatewayBinPath, "..")
		if out, err := cmd.CombinedOutput(); err != nil {
			gatewayBinErr = fmt.Errorf("go build: %v\n%s", err, out)
		}
	})
	if gatewayBinErr != nil {
		t.Fatal(gatewayBinErr)
	}
	return gatewayBinPath
}

// gatewaySandbox is the isolated world of one test's gateways.
type gatewaySandbox struct {
	t      *testing.T
	dir    string
	env    []string
	config string
}

// newGatewaySandbox writes a config with one stdio server running script
// under sh.
func newGatewaySandbox(t *testing.T, script string) *gatewaySandbox {
	t.Helper()
	dir := t.TempDir()
	sb := &gatewaySandbox{t: t, dir: dir, config: filepath.Join(dir, "servers.yaml")}
	cfg := fmt.Sprintf(`version: "1.0"
reconnect:
  enabled: false
servers:
  - name: upstream
    transport: stdio
    stdio:
      command: sh
      args: ["-c", %q]
`, script)
	if err := os.WriteFile(sb.config, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "LEANPROXY_") {
			sb.env = append(sb.env, kv)
		}
	}
	sb.env = append(sb.env,
		"HOME="+filepath.Join(dir, "home"),
		"LEANPROXY_STATUS_DIR="+filepath.Join(dir, "status"),
		"LEANPROXY_USAGE_DIR="+filepath.Join(dir, "usage"),
		"LEANPROXY_TOOLCACHE_DIR="+filepath.Join(dir, "toolcache"),
		"LEANPROXY_PINS_FILE="+filepath.Join(dir, "pins.json"),
	)
	if err := os.MkdirAll(filepath.Join(dir, "home"), 0700); err != nil {
		t.Fatal(err)
	}
	return sb
}

func (sb *gatewaySandbox) path(name string) string { return filepath.Join(sb.dir, name) }

type gatewayProc struct {
	cmd    *exec.Cmd
	exited chan struct{}
	log    string
	stderr string
}

// start runs `server run --http addr` with extra flags. It does not wait
// for the gateway to come up.
func (sb *gatewaySandbox) start(name, addr string, extra ...string) *gatewayProc {
	sb.t.Helper()
	g := &gatewayProc{exited: make(chan struct{}), log: sb.path(name + ".log"), stderr: sb.path(name + ".stderr")}
	stderr, err := os.Create(g.stderr)
	if err != nil {
		sb.t.Fatal(err)
	}
	defer stderr.Close()
	args := append([]string{"server", "run", "--http", addr, "--no-auth", "--config", sb.config, "--log-file", g.log}, extra...)
	g.cmd = exec.Command(gatewayBinary(sb.t), args...)
	g.cmd.Env = sb.env
	g.cmd.Stderr = stderr
	if err := g.cmd.Start(); err != nil {
		sb.t.Fatal(err)
	}
	go func() { _ = g.cmd.Wait(); close(g.exited) }()
	sb.t.Cleanup(func() {
		select {
		case <-g.exited:
		default:
			_ = g.cmd.Process.Kill()
			<-g.exited
		}
	})
	return g
}

func (g *gatewayProc) waitExit(t *testing.T, timeout time.Duration) {
	t.Helper()
	select {
	case <-g.exited:
	case <-time.After(timeout):
		t.Fatalf("gateway (pid %d) still running after %s\nlog:\n%s", g.cmd.Process.Pid, timeout, g.logText())
	}
}

func (g *gatewayProc) running() bool {
	select {
	case <-g.exited:
		return false
	default:
		return true
	}
}

func (g *gatewayProc) logText() string {
	data, _ := os.ReadFile(g.log)
	stderr, _ := os.ReadFile(g.stderr)
	return string(data) + string(stderr)
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func accepts(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// waitRecorded waits until the gateway has recorded its child pid for the
// orphan sweep of the next one. The child writes its own pid as soon as it
// runs: a gateway killed in between leaves an orphan nobody knows about.
func (g *gatewayProc) waitRecorded(t *testing.T, sb *gatewaySandbox, pid int) {
	t.Helper()
	record := filepath.Join(sb.path("status"), fmt.Sprintf("children-%d.json", g.cmd.Process.Pid))
	eventually(t, 5*time.Second, "the gateway to record its child", func() bool {
		data, err := os.ReadFile(record)
		return err == nil && strings.Contains(string(data), strconv.Itoa(pid))
	})
}

func filePIDs(path string) []int {
	data, _ := os.ReadFile(path)
	var pids []int
	for _, f := range strings.Fields(string(data)) {
		if pid, err := strconv.Atoi(f); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// 4a: a gateway that loses the race for the MCP port exits before it has
// started any upstream server.
func TestGatewayBindsBeforeStartingUpstreams(t *testing.T) {
	spawns := filepath.Join(t.TempDir(), "spawns")
	sb := newGatewaySandbox(t, fmt.Sprintf(`echo $$ >> %q; exec cat`, spawns))
	addr := freeAddr(t)

	first := sb.start("first", addr)
	eventually(t, 15*time.Second, "the first gateway", func() bool { return accepts(addr) })
	eventually(t, 5*time.Second, "its upstream server", func() bool { return len(filePIDs(spawns)) == 1 })

	second := sb.start("second", addr)
	second.waitExit(t, 10*time.Second)
	if second.cmd.ProcessState.ExitCode() == 0 {
		t.Errorf("the second gateway exited 0 although the port was taken")
	}
	if !strings.Contains(second.logText(), "address already in use") {
		t.Errorf("the second gateway did not report the bind failure:\n%s", second.logText())
	}
	if got := filePIDs(spawns); len(got) != 1 {
		t.Errorf("the losing gateway started upstream servers: %d spawns, want 1", len(got))
	}
	if !first.running() || !accepts(addr) {
		t.Error("the first gateway did not survive")
	}
	// The loser leaves no status file behind.
	entries, _ := os.ReadDir(sb.path("status"))
	for _, e := range entries {
		if strings.Contains(e.Name(), strconv.Itoa(second.cmd.Process.Pid)) {
			t.Errorf("the losing gateway left %s behind", e.Name())
		}
	}
}

// 4b: with --dashboard-optional (what `connect` passes with the default
// dashboard address) a taken dashboard port does not keep MCP from
// starting; without it, the start fails as before.
func TestGatewayDashboardBindFailure(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	dash := taken.Addr().String()

	t.Run("optional", func(t *testing.T) {
		sb := newGatewaySandbox(t, "exec cat")
		addr := freeAddr(t)
		g := sb.start("gw", addr, "--dashboard-bind", dash, "--dashboard-token-file", sb.path("dash.token"), "--dashboard-optional")
		eventually(t, 15*time.Second, "the MCP front end", func() bool { return accepts(addr) || !g.running() })
		if !g.running() {
			t.Fatalf("the gateway exited:\n%s", g.logText())
		}
		eventually(t, 5*time.Second, "the warning", func() bool {
			return strings.Contains(g.logText(), "continuing without the dashboard")
		})
	})

	t.Run("explicit", func(t *testing.T) {
		spawns := filepath.Join(t.TempDir(), "spawns")
		sb := newGatewaySandbox(t, fmt.Sprintf(`echo $$ >> %q; exec cat`, spawns))
		addr := freeAddr(t)
		g := sb.start("gw", addr, "--dashboard-bind", dash, "--dashboard-token-file", sb.path("dash.token"))
		g.waitExit(t, 10*time.Second)
		if g.cmd.ProcessState.ExitCode() == 0 {
			t.Error("an explicitly requested dashboard that cannot bind must fail the start")
		}
		if !strings.Contains(g.logText(), "dashboard") {
			t.Errorf("the failure does not name the dashboard:\n%s", g.logText())
		}
		if accepts(addr) {
			t.Error("the MCP port is still bound")
		}
		if got := filePIDs(spawns); len(got) != 0 {
			t.Errorf("upstream servers were started (%d) before the dashboard bind failed", len(got))
		}
		if entries, _ := os.ReadDir(sb.path("status")); len(entries) != 0 {
			t.Errorf("files left in the status directory: %v", entries)
		}
	})
}

// 4c and 3e: on SIGTERM the dashboard port is released at once, while the
// upstream servers are still stopping; a second signal ends the shutdown
// immediately, without leaving a child behind.
func TestGatewayShutdownOrderAndSecondSignal(t *testing.T) {
	spawns := filepath.Join(t.TempDir(), "spawns")
	// An upstream server that ignores SIGTERM: stopping it takes the whole
	// grace period.
	sb := newGatewaySandbox(t, fmt.Sprintf(`trap '' TERM; echo $$ >> %q; while :; do sleep 1; done`, spawns))
	addr, dash := freeAddr(t), freeAddr(t)
	g := sb.start("gw", addr, "--dashboard-bind", dash, "--dashboard-token-file", sb.path("dash.token"))
	eventually(t, 15*time.Second, "the gateway", func() bool { return accepts(addr) && accepts(dash) })
	eventually(t, 5*time.Second, "the upstream server", func() bool { return len(filePIDs(spawns)) == 1 })
	child := filePIDs(spawns)[0]
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })

	if err := g.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// Both ports are free well before the stubborn child is dealt with.
	eventually(t, 1500*time.Millisecond, "the dashboard and MCP ports to be released", func() bool {
		return !accepts(dash) && !accepts(addr)
	})
	if !g.running() || !alive(child) {
		t.Fatal("the shutdown did not wait for the upstream server's grace period")
	}

	// Still stopping (the pools start after a 2 s delay, then SIGTERM, then
	// 5 s of grace): a second signal means now.
	time.Sleep(200 * time.Millisecond)
	second := time.Now()
	if err := g.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	g.waitExit(t, 2*time.Second)
	t.Logf("exited %s after the second signal", time.Since(second).Round(time.Millisecond))
	eventually(t, 2*time.Second, "the upstream server to be killed", func() bool { return !alive(child) })
	entries, _ := os.ReadDir(sb.path("status"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "proxy-") {
			t.Errorf("status file %s left behind", e.Name())
		}
	}
}

// 3e: an orderly shutdown with a stubborn upstream server finishes well
// inside a service manager's patience (launchd: about 20 s).
func TestGatewayShutdownIsBounded(t *testing.T) {
	spawns := filepath.Join(t.TempDir(), "spawns")
	sb := newGatewaySandbox(t, fmt.Sprintf(`trap '' TERM; echo $$ >> %q; while :; do sleep 1; done`, spawns))
	addr := freeAddr(t)
	g := sb.start("gw", addr)
	eventually(t, 15*time.Second, "the gateway", func() bool { return accepts(addr) })
	eventually(t, 5*time.Second, "the upstream server", func() bool { return len(filePIDs(spawns)) == 1 })
	child := filePIDs(spawns)[0]
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })

	start := time.Now()
	_ = g.cmd.Process.Signal(syscall.SIGTERM)
	g.waitExit(t, 15*time.Second)
	t.Logf("orderly shutdown took %s", time.Since(start).Round(time.Millisecond))
	if g.cmd.ProcessState.ExitCode() != 0 {
		t.Errorf("exit code %d\n%s", g.cmd.ProcessState.ExitCode(), g.logText())
	}
	if alive(child) {
		t.Error("the upstream server outlived the gateway")
	}
	if entries, _ := os.ReadDir(sb.path("status")); len(entries) != 0 {
		t.Errorf("files left in the status directory: %v", entries)
	}
}

// 3b: what a killed gateway left running is stopped by the next one.
func TestGatewaySweepsOrphansOfAKilledGateway(t *testing.T) {
	spawns := filepath.Join(t.TempDir(), "spawns")
	// It keeps its stdin closed, so it does not notice the gateway dying.
	sb := newGatewaySandbox(t, fmt.Sprintf(`echo $$ >> %q; exec sleep 300 < /dev/null`, spawns))
	addr := freeAddr(t)
	first := sb.start("first", addr)
	eventually(t, 15*time.Second, "the first gateway", func() bool { return accepts(addr) })
	eventually(t, 5*time.Second, "its upstream server", func() bool { return len(filePIDs(spawns)) == 1 })
	orphan := filePIDs(spawns)[0]
	t.Cleanup(func() { _ = syscall.Kill(orphan, syscall.SIGKILL) })

	registry := filepath.Join(sb.path("status"), fmt.Sprintf("children-%d.json", first.cmd.Process.Pid))
	first.waitRecorded(t, sb, orphan)

	_ = first.cmd.Process.Kill()
	first.waitExit(t, 5*time.Second)
	if runtime.GOOS != "linux" && !alive(orphan) {
		t.Fatal("the upstream server died with the gateway: nothing to sweep")
	}

	second := sb.start("second", addr)
	eventually(t, 15*time.Second, "the second gateway", func() bool { return accepts(addr) })
	eventually(t, 5*time.Second, "the orphan to be stopped", func() bool { return !alive(orphan) })
	eventually(t, 5*time.Second, "the dead gateway's registry file to be removed", func() bool {
		_, err := os.Stat(registry)
		return os.IsNotExist(err)
	})
	if runtime.GOOS != "linux" {
		eventually(t, 5*time.Second, "the sweep to be logged", func() bool {
			return strings.Contains(second.logText(), "stopping orphaned upstream server")
		})
	}
	eventually(t, 5*time.Second, "the second gateway's own server", func() bool { return len(filePIDs(spawns)) == 2 })
}

// A signal that arrives while the gateway is still starting (its port is
// bound first, so a supervisor can already see it) is not lost and does
// not kill the process outright: the gateway finishes starting, shuts down
// in order and leaves no upstream server behind.
//
// The start is made slow enough to hit by an orphan of a killed gateway
// that ignores SIGTERM: the sweep waits for it before the servers start.
func TestGatewaySignalDuringStartupShutsDownInOrder(t *testing.T) {
	spawns := filepath.Join(t.TempDir(), "spawns")
	sb := newGatewaySandbox(t, fmt.Sprintf(`trap '' TERM; echo $$ >> %q; while :; do sleep 1; done < /dev/null`, spawns))
	addr := freeAddr(t)
	first := sb.start("first", addr)
	eventually(t, 15*time.Second, "the first gateway", func() bool { return accepts(addr) })
	eventually(t, 5*time.Second, "its upstream server", func() bool { return len(filePIDs(spawns)) == 1 })
	orphan := filePIDs(spawns)[0]
	t.Cleanup(func() { _ = syscall.Kill(-orphan, syscall.SIGKILL) })
	first.waitRecorded(t, sb, orphan)
	_ = first.cmd.Process.Kill()
	first.waitExit(t, 5*time.Second)

	g := sb.start("second", addr)
	eventually(t, 15*time.Second, "the port to be bound", func() bool { return accepts(addr) })
	if err := g.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	g.waitExit(t, 20*time.Second)
	if code := g.cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("exit code %d (%s): the signal killed the gateway while it was starting\n%s", code, g.cmd.ProcessState, g.logText())
	}
	for _, pid := range filePIDs(spawns) {
		t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
		eventually(t, 5*time.Second, "every upstream server to be stopped", func() bool { return !alive(pid) })
	}
	// (The killed first gateway's own files are still there.)
	entries, _ := os.ReadDir(sb.path("status"))
	for _, e := range entries {
		if strings.Contains(e.Name(), strconv.Itoa(g.cmd.Process.Pid)) {
			t.Errorf("%s left in the status directory", e.Name())
		}
	}
}
