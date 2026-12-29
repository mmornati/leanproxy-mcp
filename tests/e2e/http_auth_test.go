package e2e

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Authentication of `server run --http` (#298, #309) beyond the rejections
// TestStreamableHTTP_Security covers: --no-auth off loopback names the
// reason, and the token file is generated, private and never logged.

func TestHTTPAuth_NoAuthRefusedOnNonLoopback(t *testing.T) {
	proxyBin, _ := buildLifecycleBinaries(t, t.TempDir())
	cfg := filepath.Join(t.TempDir(), "leanproxy.yaml")
	writeFile(t, cfg, "version: \"1.0\"\nservers: []\n")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, proxyBin, "server", "run", "--http", "0.0.0.0:0", "--no-auth", "--config", cfg)
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("--no-auth on 0.0.0.0 kept running instead of refusing:\n%s", out)
	}
	if err == nil {
		t.Fatalf("--no-auth on 0.0.0.0 exited 0:\n%s", out)
	}
	if !strings.Contains(string(out), "--no-auth is only allowed on a loopback --http address") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}

func TestHTTPAuth_TokenFileGenerated(t *testing.T) {
	proxyBin, _ := buildLifecycleBinaries(t, t.TempDir())
	cfg := filepath.Join(t.TempDir(), "leanproxy.yaml")
	writeFile(t, cfg, "version: \"1.0\"\nservers: []\n")
	// An empty LEANPROXY_SERVE_TOKEN counts as unset.
	p := startHTTPProxy(t, proxyBin, cfg, []string{"LEANPROXY_SERVE_TOKEN="})

	path := filepath.Join(p.home, ".config", "leanproxy", "serve.token")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode %v, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(raw))

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"tok","version":"1"}}}`
	if resp, body := p.rawRequest(t, http.MethodPost, initBody, map[string]string{"Authorization": "Bearer " + token}); resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize with the generated token: %d %s", resp.StatusCode, body)
	}
	if resp, _ := p.rawRequest(t, http.MethodPost, initBody, bearer()); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("initialize with another token: %d", resp.StatusCode)
	}
	if strings.Contains(p.logs.String(), token) {
		t.Error("the generated token was logged")
	}
}
