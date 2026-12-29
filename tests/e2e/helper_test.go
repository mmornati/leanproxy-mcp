package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// helper.go — utilities shared across story-specific *_test.go files.

// freePort asks the OS for a free TCP port. Used by HTTP-endpoint tests so we
// don't fight for a fixed port across parallel test runs.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to allocate port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// writeFile is a tiny helper to materialize arbitrary files in a temp dir.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}

// runBinaryWithTimeout runs the binary with a hard timeout. If the timeout
// elapses before the process exits, the process is killed. Used for tests that
// need to assert CLI flag acceptance (or a refusal to start) without
// waiting on long-running HTTP listeners.
func runBinaryWithTimeout(args []string, timeout time.Duration) (string, string, int) {
	wd, _ := os.Getwd()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, filepath.Join(wd, "leanproxy-mcp"), args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Dir = wd

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}

	return stdout.String(), stderr.String(), exitCode
}

// waitForHTTP polls url until it returns 2xx or timeout elapses, returning
// the response and body. This is more resilient than a single GET because
// the proxy takes a moment to bind its dashboard/metrics listener.
func waitForHTTP(t *testing.T, url string, timeout time.Duration) (*http.Response, string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode < 500 {
				return resp, string(body)
			}
			lastErr = fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
		} else {
			lastErr = err
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s after %s: %v", url, timeout, lastErr)
	return nil, ""
}

// startGateway starts the pre-built binary as `server run --http` with extra
// arguments, on a free port, and stops it when the test ends.
func startGateway(t *testing.T, configPath string, extra ...string) *httpProxy {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return startHTTPProxy(t, filepath.Join(wd, "leanproxy-mcp"), configPath, nil, extra...)
}

func mapKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
