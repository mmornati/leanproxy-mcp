package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveServeToken(t *testing.T) {
	home := t.TempDir()

	tok, src, err := resolveServeToken("", home)
	if err != nil {
		t.Fatal(err)
	}
	path := serveTokenPath(home)
	if src != path {
		t.Errorf("source = %q, want %q", src, path)
	}
	if len(tok) != 2*serveTokenBytes || strings.Trim(tok, "0123456789abcdef") != "" {
		t.Errorf("generated token %q is not %d hex characters", tok, 2*serveTokenBytes)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %v, want 0600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("token dir mode = %v, want 0700", dirInfo.Mode().Perm())
	}

	again, _, err := resolveServeToken("", home)
	if err != nil || again != tok {
		t.Fatalf("second start: token %q (err %v), want the stored %q", again, err, tok)
	}

	if got, src, _ := resolveServeToken("env-token-0123456789abcdef", home); got != "env-token-0123456789abcdef" || src != serveTokenEnv {
		t.Errorf("env token: %q from %q", got, src)
	}
	if _, _, err := resolveServeToken("short", home); err == nil {
		t.Error("short token accepted")
	}
	if _, _, err := resolveServeToken("has space in the token value", home); err == nil {
		t.Error("token with whitespace accepted")
	}

	// A group/world-readable token file is tightened, not rejected.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, _, err := resolveServeToken("", home); err != nil || got != tok {
		t.Fatalf("loose-mode token file: %q %v", got, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("token file mode after load = %v, want 0600", info.Mode().Perm())
	}

	// An empty token file is an error, never an empty token.
	if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveServeToken("", home); err == nil {
		t.Error("empty token file accepted")
	}
}
