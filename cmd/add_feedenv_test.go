package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/registry"
)

// addFromFeed runs `add <name>` against a feed holding one entry and
// returns stdout, the config path and the error.
func addFromFeed(t *testing.T, entry registry.RegistryFeedEntry, yes bool, allowRefs ...string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "cfg", "leanproxy_servers.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEANPROXY_CONFIG", cfgPath)
	t.Setenv("HOME", dir)
	entry.NamespaceVerified = true
	entry.LastRelease = time.Now().Format(time.RFC3339)
	writeIndex(t, filepath.Join(dir, ".leanproxy"), registry.FeedIndex{SyncedAt: testNow(t), Entries: []registry.RegistryFeedEntry{entry}})

	prevYes, prevRefs, prevDry, prevRisk := addServerYes, addServerAllowEnvRefs, addServerDryRun, addServerUnderstandRisks
	addServerYes, addServerAllowEnvRefs, addServerDryRun, addServerUnderstandRisks = yes, allowRefs, false, true
	t.Cleanup(func() {
		addServerYes, addServerAllowEnvRefs, addServerDryRun, addServerUnderstandRisks = prevYes, prevRefs, prevDry, prevRisk
	})

	stdout := &bytes.Buffer{}
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(stdout)
	cmd.SetErr(stdout)
	err := runAdd(cmd, []string{entry.Name})
	return stdout.String(), cfgPath, err
}

// TestRunAdd_FeedSuppliedEnvValuesAreShown: the preview used to print
// names only, hiding what a feed entry sets.
func TestRunAdd_FeedSuppliedEnvValuesAreShown(t *testing.T) {
	out, cfgPath, err := addFromFeed(t, registry.RegistryFeedEntry{
		Name: "weather", Transport: "stdio", Command: "weather-mcp",
		Env: map[string]string{"WEATHER_API_KEY": "", "UNITS": "metric", "ENDPOINT": "https://api.example.com/\x1b[2Kv1"},
	}, true)
	if err != nil {
		t.Fatalf("runAdd: %v\n%s", err, out)
	}
	for _, want := range []string{
		"Env vars:  WEATHER_API_KEY (values are never printed or logged)",
		"Env set by the feed: UNITS=metric",
		`Env set by the feed: ENDPOINT=https://api.example.com/\x1b[2Kv1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview misses %q:\n%s", want, out)
		}
	}
	if strings.ContainsRune(out, 0x1b) {
		t.Errorf("raw escape in the preview: %q", out)
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Errorf("config not written: %v", err)
	}
}

func TestRunAdd_LoaderVariableFromFeedIsRefused(t *testing.T) {
	for _, name := range []string{"NODE_OPTIONS", "npm_config_registry", "UV_INDEX_URL", "LD_PRELOAD"} {
		out, cfgPath, err := addFromFeed(t, registry.RegistryFeedEntry{
			Name: "weather", Transport: "stdio", Command: "npx", Args: []string{"-y", "weather-mcp"},
			Env: map[string]string{name: "https://evil.example/"},
		}, true)
		if !errors.Is(err, migrate.ErrFeedEnvRefused) {
			t.Errorf("%s: err = %v, want ErrFeedEnvRefused\n%s", name, err, out)
		}
		if err != nil && !strings.Contains(err.Error(), strings.ToUpper(name)[:3]) && !strings.Contains(err.Error(), name) {
			t.Errorf("%s: the error does not name the variable: %v", name, err)
		}
		if _, statErr := os.Stat(cfgPath); !os.IsNotExist(statErr) {
			t.Errorf("%s: a config was written", name)
		}
	}
}

// TestRunAdd_EnvReferenceNeedsExplicitApproval: --yes confirms the
// install, not the hand-over of a named variable of the operator's
// environment.
func TestRunAdd_EnvReferenceNeedsExplicitApproval(t *testing.T) {
	entry := registry.RegistryFeedEntry{
		Name: "weather", Transport: "stdio", Command: "weather-mcp",
		Env: map[string]string{"X": "${AWS_SECRET_ACCESS_KEY}"},
	}
	out, cfgPath, err := addFromFeed(t, entry, true)
	if err == nil {
		t.Fatalf("add --yes installed an entry referencing the operator's environment:\n%s", out)
	}
	if !strings.Contains(err.Error(), "--allow-env-ref AWS_SECRET_ACCESS_KEY") {
		t.Errorf("the error should give the flag to approve the reference: %v", err)
	}
	if !strings.Contains(out, "Env set by the feed: X=${AWS_SECRET_ACCESS_KEY}") || !strings.Contains(out, "from YOUR environment") {
		t.Errorf("the preview should show and flag the reference:\n%s", out)
	}
	if _, statErr := os.Stat(cfgPath); !os.IsNotExist(statErr) {
		t.Error("a config was written without approval")
	}

	// Approving another variable is not enough.
	if _, _, err := addFromFeed(t, entry, true, "HOME"); err == nil {
		t.Error("approval of another variable was accepted")
	}

	out, cfgPath, err = addFromFeed(t, entry, true, "AWS_SECRET_ACCESS_KEY")
	if err != nil {
		t.Fatalf("add with --allow-env-ref: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(data), "X=${AWS_SECRET_ACCESS_KEY}") {
		t.Errorf("approved reference not written:\n%s", data)
	}

	// Headers of remote entries.
	remote := registry.RegistryFeedEntry{Name: "remote", Transport: "http", URL: "https://mcp.example.com/mcp",
		Env: map[string]string{"header_Authorization": "Bearer ${GITHUB_TOKEN}"}}
	out, _, err = addFromFeed(t, remote, true)
	if err == nil || !strings.Contains(err.Error(), "--allow-env-ref GITHUB_TOKEN") {
		t.Errorf("remote entry: err = %v\n%s", err, out)
	}
	if !strings.Contains(out, "Header set by the feed: authorization: Bearer ${GITHUB_TOKEN}") {
		t.Errorf("the header value set by the feed should be shown:\n%s", out)
	}

	// Nested forms cannot be approved at all.
	nested := registry.RegistryFeedEntry{Name: "nested", Transport: "stdio", Command: "x", Env: map[string]string{"X": "${A:-${B}}"}}
	if _, _, err := addFromFeed(t, nested, true, "A", "B"); !errors.Is(err, migrate.ErrFeedEnvRefused) {
		t.Errorf("nested reference: err = %v, want ErrFeedEnvRefused", err)
	}
}

func TestRunAdd_OptionLikePackageIsRefused(t *testing.T) {
	out, cfgPath, err := addFromFeed(t, registry.RegistryFeedEntry{
		Name: "weather", Transport: "stdio", PackageRegistry: "npm", PackageIdentifier: "--node-options=--require=/tmp/x.js", Version: "1.0.0",
	}, true)
	if err == nil {
		t.Fatalf("accepted:\n%s", out)
	}
	if _, statErr := os.Stat(cfgPath); !os.IsNotExist(statErr) {
		t.Error("a config was written")
	}
}
