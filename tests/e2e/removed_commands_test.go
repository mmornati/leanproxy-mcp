package e2e

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The `serve` command is gone, with the two reports only it could fill:
// `cache stats` (Anthropic prompt-cache savings) and `cache --semantic`.
// Each still answers with an explanation and a non-zero exit code, whatever
// flags follow, and never starts a proxy.
func TestRemovedCommands_ExplainThemselves(t *testing.T) {
	proxyBin, _ := buildProtoBinaries(t)
	serve := []string{"leanproxy-mcp server run --http 127.0.0.1:8765", "leanproxy-mcp connect"}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"serve"}, serve},
		{[]string{"serve", "--help"}, serve},
		{[]string{"serve", "--listen", "127.0.0.1:0", "--upstream", "http://127.0.0.1:1", "--metrics-bind", "off"}, serve},
		{[]string{"serve", "--no-such-flag", "extra", "args"}, serve},
		{[]string{"--log-level", "debug", "serve", "--no-auth"}, serve},
		{[]string{"cache", "stats"}, []string{"cache stats", "removed"}},
		{[]string{"cache", "stats", "--json"}, []string{"cache stats", "removed"}},
		{[]string{"cache", "--semantic"}, []string{"--semantic", "removed"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var stdout, stderr strings.Builder
			cmd := exec.CommandContext(ctx, proxyBin, tc.args...)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if ctx.Err() != nil {
				t.Fatal("the command kept running")
			}
			if err == nil {
				t.Fatalf("exit code 0; stdout %q stderr %q", stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("wrote to stdout: %q", stdout.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr lacks %q:\n%s", want, stderr.String())
				}
			}
		})
	}
}
