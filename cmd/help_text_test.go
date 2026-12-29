package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/toolpin"
)

// No help text names the program by a name it does not have, and no
// backquoted word in a usage string replaces the flag's type.
func TestHelpTexts(t *testing.T) {
	wrongName := regexp.MustCompile("(^|[\\s`'\"])leanproxy (add|marketplace|compactor|tools|server|status|doctor|connect)\\b")
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		for _, text := range []string{c.Short, c.Long, c.Example, c.Flags().FlagUsages()} {
			if m := wrongName.FindString(text); m != "" {
				t.Errorf("%s: help says %q, the program is leanproxy-mcp", c.CommandPath(), strings.TrimSpace(m))
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(RootCmd)
	if usage := runCmd.Flags().FlagUsages(); !strings.Contains(usage, "--idle-exit duration") {
		t.Errorf("--idle-exit does not show its type:\n%s", usage)
	}
}

// --config reaches the gateway connect starts, as an absolute path: the
// gateway runs in another directory.
func TestConnectGatewaySpec_Config(t *testing.T) {
	want, err := filepath.Abs("some/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := connectGatewaySpec("http://127.0.0.1:8765/mcp", t.TempDir(), "off", "some/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	args := spec.args()
	if i := slices.Index(args, "--config"); i < 0 || args[i+1] != want {
		t.Errorf("args = %v, want --config %s", args, want)
	}
	spec, err = connectGatewaySpec("http://127.0.0.1:8765/mcp", t.TempDir(), "off", "")
	if err != nil || slices.Contains(spec.args(), "--config") {
		t.Errorf("without --config: %v, %v", spec.args(), err)
	}
}

func TestValidatePatterns_DefaultConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mine.yaml")
	t.Setenv("LEANPROXY_CONFIG", path)
	prev := bouncerConfigPath
	bouncerConfigPath = ""
	t.Cleanup(func() { bouncerConfigPath = prev })
	c := &cobra.Command{}
	c.SetContext(context.Background())
	c.SetOut(&bytes.Buffer{})
	if err := validatePatternsCmd.RunE(c, nil); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want it to name %s", err, path)
	}
	if err := os.WriteFile(path, []byte("servers: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validatePatternsCmd.RunE(c, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyCheck_NoServers(t *testing.T) {
	err := runPolicyCheck(&bytes.Buffer{}, &migrate.Config{}, nil, "a.b", nil, false)
	if err == nil || !strings.Contains(err.Error(), "no servers configured") {
		t.Fatalf("err = %v", err)
	}
}

// doctor's MCP03 verdict follows what the mode really withholds.
func TestDoctorPinningFollowsTheMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pins.json")
	t.Setenv(toolpin.PinsFileEnv, path)
	store, err := toolpin.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(f *toolpin.File) error {
		f.Servers["s"] = &toolpin.ServerPins{Tools: map[string]*toolpin.ToolPin{
			"changed": {Hash: "a", Pending: &toolpin.Observed{Hash: "b"}},
			"new":     {Pending: &toolpin.Observed{Hash: "c"}, Baseline: "c"},
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[toolpin.Mode]struct {
		mode, drift SecurityStatus
		evidence    string
	}{
		toolpin.ModeAudit: {StatusWarn, StatusWarn, "0 withheld, 2 usable"},
		toolpin.ModeWarn:  {StatusOK, StatusWarn, "1 withheld, 1 usable"},
		toolpin.ModeBlock: {StatusOK, StatusOK, "2 withheld, 0 usable"},
		toolpin.ModeOff:   {StatusFail, StatusInfo, "off"},
	} {
		cfg := &migrate.Config{Security: &migrate.SecurityConfig{ToolPinning: &toolpin.Config{Mode: mode}}}
		r := &SecurityReport{}
		addMCP03ToolPoisoning(r, cfg)
		got := map[string]SecurityCheck{}
		for _, cat := range r.Categories {
			for _, c := range cat.Checks {
				got[c.ID] = c
			}
		}
		if got["pinning_mode"].Status != want.mode {
			t.Errorf("%s: pinning_mode = %v, want %v", mode, got["pinning_mode"].Status, want.mode)
		}
		if d := got["unapproved_drift"]; d.Status != want.drift || !strings.Contains(d.Evidence, want.evidence) {
			t.Errorf("%s: unapproved_drift = %v %q", mode, d.Status, d.Evidence)
		}
	}
}
