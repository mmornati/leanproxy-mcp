//go:build !windows

package pool

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/internal/procinfo"
	errs "github.com/mmornati/leanproxy-mcp/pkg/errors"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/registry"
	"github.com/stretchr/testify/require"
)

// Tests for the process-lifecycle fixes: leftover process groups, the
// crash reason on stderr, request-triggered restarts, stalled handshakes,
// the orphan sweep and panics while handling upstream input.

func shServer(name, script string) *migrate.ServerConfig {
	return &migrate.ServerConfig{
		Name:         name,
		Transport:    registry.TransportStdio,
		Stdio:        &migrate.StdioConfig{Command: "sh", Args: []string{"-c", script}},
		TimeoutValue: 5 * time.Second,
	}
}

// lifecyclePool is a pool whose servers are not restarted automatically,
// so a test sees exactly the restarts its own requests cause.
func lifecyclePool(t *testing.T, backoff time.Duration) *StdioPool {
	t.Helper()
	if testing.Short() {
		t.Skip("spawns processes")
	}
	p := NewStdioPool(5, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.stopGrace = testStopGrace
	p.SetReconnect(ReconnectSettings{Disabled: true, RestartBackoff: backoff})
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func pidAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func readPIDs(t *testing.T, path string) []int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var pids []int
	for _, f := range strings.Fields(string(data)) {
		if pid, err := strconv.Atoi(f); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// 3a: a wrapper that dies leaves the process it started in its group; the
// crash path must stop it (it used to stay forever).
func TestCrashSweepsWhatTheServerLeftInItsGroup(t *testing.T) {
	p := lifecyclePool(t, time.Second)
	pidFile := filepath.Join(t.TempDir(), "pids")
	// The background sleep stands for the real server behind npx/uvx/sh -c:
	// same process group, and it holds the wrapper's stdout and stderr.
	script := fmt.Sprintf(`sleep 300 & echo $! >> %q; read line; exit 1`, pidFile)
	require.NoError(t, p.StartServer(context.Background(), shServer("wrapper", script)))

	waitFor(t, 5*time.Second, "the grandchild's pid", func() bool { return len(readPIDs(t, pidFile)) == 1 })
	grandchild := readPIDs(t, pidFile)[0]
	t.Cleanup(func() { _ = syscall.Kill(grandchild, syscall.SIGKILL) })
	require.True(t, pidAlive(grandchild))

	start := time.Now()
	resp, err := p.SendRequestToServer(context.Background(), "wrapper", "tools/list", nil, 5*time.Second)
	require.True(t, err != nil || (resp != nil && resp.Error != nil), "the wrapper exited: the request must fail")
	require.Less(t, time.Since(start), 4*time.Second, "the request must fail when the wrapper exits, not at its timeout")

	waitFor(t, 5*time.Second, "the grandchild to be stopped", func() bool { return !pidAlive(grandchild) })
	waitFor(t, 5*time.Second, "the error state", func() bool {
		state, _ := p.GetServerState("wrapper")
		return state == StateError
	})
}

// 3c: the last thing a server writes on stderr before it dies (why it
// died) is in the error its callers get, every time.
func TestCrashErrorQuotesTheLastStderrLines(t *testing.T) {
	p := lifecyclePool(t, time.Second)
	const iters = 40
	for i := 0; i < iters; i++ {
		name := fmt.Sprintf("dying-%d", i)
		reason := fmt.Sprintf("fatal: cannot open database %d", i)
		script := fmt.Sprintf(`read line; echo "starting up" >&2; echo %q >&2; exit 3`, reason)
		require.NoError(t, p.StartServer(context.Background(), shServer(name, script)))

		resp, err := p.SendRequestToServer(context.Background(), name, "tools/list", nil, 5*time.Second)
		var msg string
		switch {
		case err != nil:
			msg = err.Error()
		case resp != nil && resp.Error != nil:
			msg = resp.Error.Message
		}
		if !strings.Contains(msg, reason) {
			t.Fatalf("iteration %d: the error does not quote the crash reason %q: %q", i, reason, msg)
		}
	}
}

// 3d: a server that dies on every start is not forked once per request.
func TestBrokenServerIsRestartedOncePerBackoffNotPerRequest(t *testing.T) {
	const backoff = 1500 * time.Millisecond
	p := lifecyclePool(t, backoff)
	spawns := filepath.Join(t.TempDir(), "spawns")
	// Every generation records itself, then dies on its first input.
	script := fmt.Sprintf(`echo $$ >> %q; read line; exit 1`, spawns)
	require.NoError(t, p.StartServer(context.Background(), shServer("broken", script)))
	spawned := func() int { return len(readPIDs(t, spawns)) }
	waitFor(t, 5*time.Second, "the first generation", func() bool { return spawned() == 1 })

	// Hammer it for less than one backoff period.
	var notHealthy int
	var lastErr error
	begin := time.Now()
	for time.Since(begin) < backoff-500*time.Millisecond {
		_, err := p.SendRequestToServer(context.Background(), "broken", "tools/list", nil, 2*time.Second)
		if err != nil && stderrors.Is(err, ErrServerNotHealthy) {
			notHealthy++
			lastErr = err
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Generation 1, plus one immediate restart after its first failure.
	// The second failure in a row has to wait for the backoff.
	require.Equal(t, 2, spawned(), "requests within one backoff period forked the server again")
	require.Greater(t, notHealthy, 3, "the requests in between must fail fast with ErrServerNotHealthy")
	require.Contains(t, lastErr.Error(), "next restart attempt in")
	require.Contains(t, lastErr.Error(), "not healthy") // pkg/mcp's error hints match on this text

	// Once the backoff has passed, a request starts it again: use still
	// revives a server whose automatic restarts are off or exhausted.
	waitFor(t, backoff+3*time.Second, "the restart after the backoff", func() bool {
		_, _ = p.SendRequestToServer(context.Background(), "broken", "tools/list", nil, 2*time.Second)
		return spawned() >= 3
	})
	server := p.servers["broken"]
	server.mu.Lock()
	failures := server.reviveFailures
	server.mu.Unlock()
	require.GreaterOrEqual(t, failures, 2)
}

func TestGetServerNotHealthyIsATypedError(t *testing.T) {
	p := lifecyclePool(t, time.Second)
	require.NoError(t, p.StartServer(context.Background(), shServer("stopped", "sleep 300")))
	require.NoError(t, p.StopServer("stopped"))
	_, err := p.GetServer("stopped")
	require.ErrorIs(t, err, ErrServerNotHealthy)
	require.Equal(t, "pool: server stopped not healthy", err.Error())
	_, err = p.GetServer("absent")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrServerNotHealthy)

	// A server stopped on purpose did not fail: a request starts it again
	// at once, whatever the backoff.
	server := p.servers["stopped"]
	gen := server.generation.Load()
	_, err = p.GetOrStartServer(context.Background(), "stopped")
	require.NoError(t, err)
	require.Equal(t, gen+1, server.generation.Load())
}

func TestReviveDelay(t *testing.T) {
	for failures, want := range map[int]time.Duration{0: 0, 1: 0, 2: time.Second, 3: 2 * time.Second, 4: 4 * time.Second, 8: time.Minute, 50: time.Minute} {
		if got := reviveDelay(time.Second, failures); got != want {
			t.Errorf("reviveDelay(1s, %d) = %s, want %s", failures, got, want)
		}
	}
}

// 3d: several crash reports for the same failure arm one restart, and
// charge the restart budget once.
func TestScheduleRestartIsSingleFlight(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes")
	}
	s := newServerV2("single", StdioServerConfig{Name: "single", Command: "sleep", Args: []string{"300"}, StopGracePeriod: testStopGrace}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.applyReconnect(ReconnectSettings{RestartBackoff: 100 * time.Millisecond})
	atomic.StoreInt32(&s.state, stateError)
	t.Cleanup(func() { s.closed.Store(true); _ = s.stop() })

	for i := 0; i < 5; i++ {
		go s.scheduleRestart(context.Background())
	}
	waitFor(t, 5*time.Second, "the restart", func() bool { return s.isHealthy() })
	time.Sleep(300 * time.Millisecond) // any second restart would have fired by now
	s.mu.Lock()
	count, armed := s.restartCount, s.restartArmed
	s.mu.Unlock()
	require.Equal(t, 1, count, "the restart budget was charged more than once for one failure")
	require.Equal(t, uint64(1), s.generation.Load())
	require.False(t, armed, "the restart loop did not finish")
}

// 3f: with no health checker and automatic restarts off, a server that
// never answers initialize is replaced by a later request.
func TestStalledHandshakeIsReplacedByARequest(t *testing.T) {
	p := lifecyclePool(t, 50*time.Millisecond)
	bin := concurrentMCPBinary(t)
	marker := filepath.Join(t.TempDir(), "second-run")
	// First generation: alive, reads nothing, answers nothing. Second:
	// a working MCP server.
	script := fmt.Sprintf(`if [ -f %q ]; then exec %q; fi; touch %q; exec sleep 300`, marker, bin, marker)
	require.NoError(t, p.StartServer(context.Background(), shServer("mute", script)))
	server := p.servers["mute"]
	server.handshakeStallOverride = 300 * time.Millisecond

	_, err := p.SendRequestToServer(context.Background(), "mute", "tools/list", nil, 200*time.Millisecond)
	require.Error(t, err, "the first generation never answers")
	require.Equal(t, uint64(1), server.generation.Load(), "a handshake that is merely slow must not be replaced yet")

	time.Sleep(350 * time.Millisecond)
	resp, err := p.SendRequestToServer(context.Background(), "mute", "tools/list", nil, 5*time.Second)
	require.NoError(t, err)
	require.Nil(t, resp.Error)
	require.Equal(t, uint64(2), server.generation.Load())
	require.True(t, server.IsMCPInitialized())
}

// An initialize answered with an error is the server's own answer: the
// process is not replaced for it.
func TestHandshakeAnsweredWithAnErrorDoesNotRestart(t *testing.T) {
	p := lifecyclePool(t, 50*time.Millisecond)
	script := `while read -r line; do printf '%s\n' '{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"no initialize here"}}'; done`
	require.NoError(t, p.StartServer(context.Background(), shServer("refuses", script)))
	server := p.servers["refuses"]
	server.handshakeStallOverride = time.Millisecond
	for i := 0; i < 5; i++ {
		resp, err := p.SendRequestToServer(context.Background(), "refuses", "tools/list", nil, 2*time.Second)
		require.True(t, err != nil || resp.Error != nil, "the handshake was refused: the request must fail")
		time.Sleep(20 * time.Millisecond)
	}
	require.Equal(t, uint64(1), server.generation.Load())
}

// startGroup starts a process group shaped like a wrapped server (a leader
// and a child) and returns its pgid.
func startGroup(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", "sleep 300 & wait")
	configureProcAttr(cmd)
	require.NoError(t, cmd.Start())
	pgid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	return pgid
}

func writeRegistry(t *testing.T, dir string, file childRegistryFile) string {
	t.Helper()
	data, err := json.Marshal(file)
	require.NoError(t, err)
	path := filepath.Join(dir, fmt.Sprintf("%s%d%s", childRegistryPrefix, file.PID, childRegistrySuffix))
	require.NoError(t, os.WriteFile(path, data, 0600))
	return path
}

// 3b: the sweep stops the groups a dead proxy recorded, and nothing it
// cannot prove to be one of them.
func TestSweepOrphansOnlySignalsVerifiedGroups(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns processes")
	}
	if !procinfo.Supported() {
		t.Skip("no process start times on this platform")
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()

	// A proxy that is gone: a pid that existed and was reaped.
	dead := exec.Command("true")
	require.NoError(t, dead.Run())
	deadPID := dead.Process.Pid

	orphan := startGroup(t)    // recorded by the dead proxy, still the same process
	recycled := startGroup(t)  // its pid was "recorded" with another start time: someone else's process now
	bystander := startGroup(t) // recorded by a proxy that is still alive
	orphanStart, ok := procinfo.StartToken(orphan)
	require.True(t, ok)
	bystanderStart, _ := procinfo.StartToken(bystander)
	selfStart, _ := procinfo.StartToken(os.Getpid())

	deadFile := writeRegistry(t, dir, childRegistryFile{PID: deadPID, ProcStart: "long-ago", Children: []childRecord{
		{Server: "orphan", PGID: orphan, Start: orphanStart},
		{Server: "recycled", PGID: recycled, Start: "not-this-process"},
		{Server: "no-start-recorded", PGID: recycled},
		{Server: "gone", PGID: deadPID, Start: "long-ago"},
		{Server: "init", PGID: 1, Start: "x"},
	}})
	// A live proxy (this test process stands for it, under another file
	// name than its own registry would use).
	liveFile := filepath.Join(dir, childRegistryPrefix+"999999"+childRegistrySuffix)
	data, _ := json.Marshal(childRegistryFile{PID: os.Getppid(), ProcStart: func() string { s, _ := procinfo.StartToken(os.Getppid()); return s }(), Children: []childRecord{
		{Server: "bystander", PGID: bystander, Start: bystanderStart},
	}})
	require.NoError(t, os.WriteFile(liveFile, data, 0600))
	// This process's own file is never swept by itself.
	ownFile := writeRegistry(t, dir, childRegistryFile{PID: os.Getpid(), ProcStart: selfStart, Children: []childRecord{
		{Server: "bystander", PGID: bystander, Start: bystanderStart},
	}})

	res := SweepOrphans(dir, logger)

	require.Equal(t, 1, res.Groups, "exactly the verified orphan group is signaled")
	waitFor(t, 5*time.Second, "the orphan group to be gone", func() bool { return !processGroupAlive(orphan) })
	require.True(t, processGroupAlive(recycled), "a group whose leader does not have the recorded start time was signaled")
	require.True(t, processGroupAlive(bystander), "a group of a live proxy was signaled")
	require.Equal(t, 2, res.Skipped)
	require.NoFileExists(t, deadFile)
	require.FileExists(t, liveFile)
	require.FileExists(t, ownFile)

	// Nothing to do the second time.
	require.Equal(t, SweepResult{}, SweepOrphans(dir, logger))
}

// The pool records every generation it starts and forgets it once it is
// gone, so a clean shutdown leaves no file behind.
func TestChildRegistryTracksGenerations(t *testing.T) {
	p := lifecyclePool(t, time.Second)
	dir := t.TempDir()
	p.EnableChildRegistry(dir)
	path := filepath.Join(dir, fmt.Sprintf("%s%d%s", childRegistryPrefix, os.Getpid(), childRegistrySuffix))
	require.NoFileExists(t, path)

	require.NoError(t, p.StartServer(context.Background(), shServer("recorded", "sleep 300")))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var file childRegistryFile
	require.NoError(t, json.Unmarshal(data, &file))
	require.Equal(t, os.Getpid(), file.PID)
	require.Len(t, file.Children, 1)
	stats, _ := p.GetServerStats("recorded")
	require.Equal(t, stats.PID, file.Children[0].PGID)
	if procinfo.Supported() {
		require.NotEmpty(t, file.ProcStart)
		same, unknown := procinfo.Same(file.Children[0].PGID, file.Children[0].Start)
		require.True(t, same && !unknown, "the recorded start time is not the child's")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("registry mode = %v, %v", info.Mode().Perm(), err)
	}

	require.NoError(t, p.Close())
	waitFor(t, 5*time.Second, "the registry file to be removed", func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	})
}

// 2: a panic in the code handling what an upstream sent does not take the
// process down.
func TestPanicsWhileHandlingUpstreamInputAreContained(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("event handler", func(t *testing.T) {
		var hub eventHub
		called := make(chan struct{})
		hub.set(func(ServerEvent) { defer close(called); panic("handler bug") })
		hub.emit(ServerEvent{Server: "s", Kind: EventSessionStarted})
		select {
		case <-called:
		case <-time.After(2 * time.Second):
			t.Fatal("handler not called")
		}
		time.Sleep(50 * time.Millisecond) // an unrecovered panic would have ended the test binary
	})

	t.Run("notification handler", func(t *testing.T) {
		conn := newStdioConn("s", &lockedBuffer{}, logger)
		conn.onNotification = func(string, json.RawMessage) { panic("handler bug") }
		conn.handleLine([]byte(`{"jsonrpc":"2.0","method":"notifications/progress","params":{}}`))
		// The connection still works.
		ch, err := conn.register(7)
		require.NoError(t, err)
		conn.handleLine([]byte(`{"jsonrpc":"2.0","id":7,"result":{"ok":true}}`))
		require.JSONEq(t, `{"ok":true}`, string((<-ch).result))
	})

	t.Run("server-to-client request", func(t *testing.T) {
		buf := &lockedBuffer{}
		conn := newStdioConn("s", buf, logger)
		conn.onRequest = func(context.Context, string, json.RawMessage) (json.RawMessage, *errs.JSONRPCError) {
			panic("relay bug")
		}
		conn.handleLine([]byte(`{"jsonrpc":"2.0","id":"req-1","method":"roots/list"}`))
		waitFor(t, 2*time.Second, "the internal-error answer", func() bool {
			return strings.Contains(buf.String(), `"req-1"`) && strings.Contains(buf.String(), "-32603")
		})
	})

	t.Run("stdout reader", func(t *testing.T) {
		s := newServerV2("s", StdioServerConfig{Name: "s"}, logger)
		// A nil connection makes handleLine itself panic.
		require.False(t, s.handleLineSafely(nil, []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)))
		require.True(t, s.handleLineSafely(newStdioConn("s", &lockedBuffer{}, logger), []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)))
	})
}

// A forced exit (StdioPool.Kill) removes the sandbox containers itself:
// killing the runtime's CLI does not stop a container, and the process is
// about to exit without waiting for the per-generation cleanup.
func TestKillRemovesSandboxContainers(t *testing.T) {
	p := lifecyclePool(t, time.Second)
	logPath := installFakeDocker(t)
	config := StdioServerConfig{
		Name:           "boxed",
		Command:        "sh",
		Args:           []string{"-c", `while read -r line; do :; done`},
		EnvPassthrough: []string{"DOCKER_LOG"},
		Sandbox:        &migrate.SandboxConfig{Runtime: "docker", Image: "node:22-alpine", Network: "none"},
	}
	server := newServerV2(config.Name, config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	server.stopGrace = testStopGrace
	require.NoError(t, server.spawn(context.Background()))
	p.mu.Lock()
	p.servers[config.Name] = server
	p.mu.Unlock()
	server.mu.Lock()
	pid, container := server.process.Process.Pid, server.sandboxContainer
	server.mu.Unlock()
	require.NotEmpty(t, container)

	removals := func() int {
		data, _ := os.ReadFile(logPath)
		return strings.Count(string(data), "RM -f "+container)
	}
	p.Kill()
	// Kill waited for its own removal; the generation's exit path adds a
	// second one when it sees the process die.
	require.GreaterOrEqual(t, removals(), 1, "Kill returned before the container was removed")
	waitFor(t, 5*time.Second, "both removals", func() bool { return removals() == 2 })
	waitFor(t, 5*time.Second, "the runtime process to die", func() bool { return !pidAlive(pid) })
}

// Kill does not wait longer than its bound for a container runtime that
// does not answer.
func TestKillIsBoundedByAStuckContainerRuntime(t *testing.T) {
	p := lifecyclePool(t, time.Second)
	dir := t.TempDir()
	runtime := filepath.Join(dir, "docker")
	require.NoError(t, os.WriteFile(runtime, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700)) //nolint:gosec // test fixture
	server := newServerV2("stuck", StdioServerConfig{Name: "stuck", Command: "true"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	server.sandboxRuntimePath, server.sandboxContainer = runtime, "leanproxy-stuck-test-1"
	p.mu.Lock()
	p.servers["stuck"] = server
	p.mu.Unlock()

	start := time.Now()
	p.Kill()
	require.Less(t, time.Since(start), killContainersTimeout+2*time.Second)
}

// Once a server's process is reaped the server forgets its pid and group
// id: the system may hand them out again, and Kill (or anything else going
// through the server) must not signal whoever got them.
func TestExitedServerForgetsItsProcess(t *testing.T) {
	p := lifecyclePool(t, time.Hour)
	require.NoError(t, p.StartServer(context.Background(), shServer("gone", `read line; exit 3`)))
	p.mu.RLock()
	server := p.servers["gone"]
	p.mu.RUnlock()
	server.mu.Lock()
	pgid := server.pgid
	server.mu.Unlock()
	require.Positive(t, pgid)

	_, _ = p.SendRequestToServer(context.Background(), "gone", "tools/list", nil, 5*time.Second)
	waitFor(t, 5*time.Second, "the server to forget its process", func() bool {
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.process == nil && server.pgid == 0 && server.sandboxContainer == ""
	})

	// A process group that happens to carry the forgotten id later on is
	// out of Kill's reach: stand-in, an unrelated group this test owns.
	bystander := startGroup(t)
	server.mu.Lock()
	require.Zero(t, server.pgid)
	server.mu.Unlock()
	p.Kill()
	require.True(t, pidAlive(bystander))
}
