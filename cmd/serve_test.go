package cmd

import (
	"bytes"
	"strings"
	"testing"
)

// `serve` is gone: whatever follows it, it only names its replacements and
// fails.
func TestServeRemoved_ExplainsWhateverTheFlags(t *testing.T) {
	if !serveCmd.Hidden {
		t.Error("serve must not be listed in the help")
	}
	for _, args := range [][]string{
		{"serve"},
		{"serve", "--help"},
		{"serve", "--listen", "127.0.0.1:0", "--upstream", "http://127.0.0.1:1"},
		{"serve", "--no-such-flag", "extra"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			RootCmd.SetOut(&stdout)
			RootCmd.SetErr(&stderr)
			RootCmd.SetArgs(args)
			t.Cleanup(func() {
				RootCmd.SetOut(nil)
				RootCmd.SetErr(nil)
				RootCmd.SetArgs(nil)
			})
			if err := RootCmd.Execute(); err == nil {
				t.Fatal("serve must fail")
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q", stdout.String())
			}
			for _, want := range []string{"leanproxy-mcp server run --http 127.0.0.1:8765", "leanproxy-mcp connect"} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr lacks %q: %s", want, stderr.String())
				}
			}
		})
	}
}
