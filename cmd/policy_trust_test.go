package cmd

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/policy"
	"github.com/mmornati/leanproxy-mcp/pkg/toolpin"
)

// TestPolicyCheck_AnnotationTrust: `policy check` decides like the proxy:
// annotations count only for a definition tool pinning approved, and a
// rule belongs to the whole server name.
func TestPolicyCheck_AnnotationTrust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LEANPROXY_TOOLCACHE_DIR", filepath.Join(home, "toolcache"))
	pins := filepath.Join(home, "pins.json")
	t.Setenv(toolpin.PinsFileEnv, pins)
	oldPath := GlobalConfigPath
	GlobalConfigPath = filepath.Join(home, "none.yaml")
	t.Cleanup(func() { GlobalConfigPath = oldPath })

	cfg := &migrate.Config{
		Servers: []*migrate.ServerConfig{{Name: "fs"}, {Name: "fs.backup"}},
		Policy: &policy.Config{Default: "deny", Rules: []policy.Rule{
			{Match: "fs.wipe", Annotations: map[string]bool{"destructiveHint": true}, Action: "confirm"},
			{Match: "fs.*", Annotations: map[string]bool{"readOnlyHint": true}, Action: "allow"},
		}},
	}
	check := func(ref string, annotations ...string) policyCheckResult {
		t.Helper()
		e, err := policy.Compile(cfg.Policy)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := runPolicyCheck(&out, cfg, e, ref, annotations, true); err != nil {
			t.Fatal(err)
		}
		var res policyCheckResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatalf("%v: %s", err, out.String())
		}
		return res
	}

	// Nothing pinned: a claimed readOnlyHint allows nothing, and the
	// confirm rule applies without the hint.
	if res := check("fs.read", "readOnlyHint=true"); res.Decision != "deny" || res.AnnotationsTrusted {
		t.Errorf("unpinned tool: %+v", res)
	}
	// The confirm rule applies as a floor, and the default below it is
	// stricter.
	if res := check("fs.wipe"); res.Decision != "deny" || len(res.Steps) == 0 || !res.Steps[0].Floor {
		t.Errorf("unpinned tool, restrictive rule: %+v", res)
	}
	cfg.Policy.Default = "allow"
	if res := check("fs.wipe"); res.Decision != "confirm" || res.Rule != policy.RuleLabel(0, "fs.wipe") {
		t.Errorf("unpinned tool, the floor decides over the default allow: %+v", res)
	}
	cfg.Policy.Default = "deny"

	// Approved in the pin file: the annotations count.
	store, err := toolpin.OpenStore(pins)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(f *toolpin.File) error {
		now := time.Now()
		f.Servers["fs"] = &toolpin.ServerPins{FirstSeen: now, UpdatedAt: now, Tools: map[string]*toolpin.ToolPin{
			"read": {Hash: "sha256:x", FirstSeen: now, Approval: toolpin.ApprovalTOFU},
			"wipe": {Hash: "sha256:y", FirstSeen: now, Approval: toolpin.ApprovalTOFU},
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if res := check("fs.read", "readOnlyHint=true"); res.Decision != "allow" || !res.AnnotationsTrusted {
		t.Errorf("approved tool: %+v", res)
	}
	if res := check("fs.wipe"); res.Decision != "deny" {
		t.Errorf("approved tool without the hint: %+v", res)
	}
	// The rules are fs's, not fs.backup's.
	if res := check("fs.backup.read", "readOnlyHint=true"); res.Server != "fs.backup" || res.Decision != "deny" {
		t.Errorf("other server: %+v", res)
	}
	// Resources are decided under the method name.
	if res := check("fs.resources/read"); res.Decision != "deny" || res.Listed != "unknown" {
		t.Errorf("resources/read: %+v", res)
	}
}
