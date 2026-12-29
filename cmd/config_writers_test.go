package cmd

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/mmornati/leanproxy-mcp/pkg/dashboard"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
)

const writersConfig = `# header comment
policy: # policy comment
  default: allow
future_block: {kept: true}
servers:
  # alpha comment
  - name: alpha
    transport: http
    enabled: false
    future_key: kept
    http:
      url: http://127.0.0.1:1/alpha
  # beta comment
  - name: beta
    transport: http
    enabled: false
    http:
      url: http://127.0.0.1:1/beta
redaction_notes: after servers # last comment
`

// Whatever writes the config file changes only the server it is about:
// comments, the order of the keys, keys this version does not know and the
// 0600 mode survive.
func TestConfigWritersKeepTheRestOfTheFile(t *testing.T) {
	ctx := context.Background()
	manager := func(t *testing.T, path string) *serverManager {
		m, _ := newTestManager(t, "")
		m.configPath = path
		return m
	}
	install := func(name string) func(*testing.T, string) error {
		return func(_ *testing.T, path string) error {
			_, err := migrate.NewInstaller(nil, path, slog.New(slog.DiscardHandler)).Install(ctx,
				migrate.CacheEntry{Name: name, Transport: "http", URL: "http://127.0.0.1:1/installed"},
				migrate.InstallOptions{Force: true})
			return err
		}
	}
	const added, alphaGone = "added", "-"
	for name, tc := range map[string]struct {
		write func(t *testing.T, path string) error
		want  string // text the write must add; alphaGone when it removes alpha
	}{
		"server add": {func(t *testing.T, _ string) error {
			prev := addFlags.url
			addFlags.url = "http://127.0.0.1:1/added"
			t.Cleanup(func() { addFlags.url = prev })
			c := &cobra.Command{}
			c.Flags().String("transport", "", "")
			return runServerAdd(c, []string{added})
		}, "name: added"},
		"server enable":  {func(*testing.T, string) error { return runServerEnable(nil, []string{"alpha"}) }, "enabled: true"},
		"server disable": {func(*testing.T, string) error { return runServerDisable(nil, []string{"alpha"}) }, "enabled: false"},
		"server remove": {func(t *testing.T, _ string) error {
			answerYes(t)
			return runServerRemove(nil, []string{"alpha"})
		}, alphaGone},
		"dashboard add": {func(t *testing.T, path string) error {
			return manager(t, path).AddServer(ctx, dashboard.ServerSpec{Name: added, Transport: "http", URL: "http://127.0.0.1:1/x"})
		}, "name: added"},
		"dashboard enable": {func(t *testing.T, path string) error {
			return manager(t, path).SetServerEnabled(ctx, "alpha", true)
		}, "enabled: true"},
		"dashboard remove": {func(t *testing.T, path string) error {
			return manager(t, path).RemoveServer(ctx, "alpha")
		}, alphaGone},
		"migrate": {func(_ *testing.T, path string) error {
			_, err := migrate.AppendServers(ctx, path, []*migrate.ServerConfig{{Name: added, Transport: migrate.TransportHTTP, HTTP: &migrate.HTTPConfig{URL: "http://127.0.0.1:1/x"}}})
			return err
		}, "name: added"},
		"registry install": {install(added), "name: added"},
		"registry update":  {install("alpha"), "http://127.0.0.1:1/installed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			_, path := newTestManager(t, writersConfig)
			t.Setenv("LEANPROXY_CONFIG", path)
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := tc.write(t, path); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			got := string(data)
			kept := []string{"# header comment", "policy: # policy comment", "future_block: {kept: true}", "servers:"}
			if tc.want == alphaGone {
				if strings.Contains(got, "alpha") {
					t.Errorf("alpha is still there:\n%s", got)
				}
			} else {
				kept = append(kept, "# alpha comment", "name: alpha", "future_key: kept")
				if !strings.Contains(got, tc.want) {
					t.Errorf("%q was not written:\n%s", tc.want, got)
				}
			}
			kept = append(kept, "# beta comment", "name: beta", "redaction_notes: after servers # last comment")
			at := 0
			for _, k := range kept {
				i := strings.Index(got[at:], k)
				if i < 0 {
					t.Fatalf("%q is lost or moved:\n%s", k, got)
				}
				at += i
			}
			if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
				t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
			}
			if _, err := migrate.LoadConfig(ctx, path); err != nil {
				t.Errorf("the written file does not load: %v", err)
			}
		})
	}
}

// answerYes makes the next prompt on stdin read "y".
func answerYes(t *testing.T) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.WriteString("y\n")
	_ = w.Close()
	prev := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = prev; _ = r.Close() })
}
