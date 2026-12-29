package migrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// editFixture is in the encoder's own layout. (A comment after the last
// setting of an entry is kept, but aligned with that setting.)
const editFixture = `# my config
policy: # before servers on purpose
    default: allow
x-future: {kept: true}
defaults: &defaults
    timeout: 10s
servers:
    # the first one
    - name: alpha
      transport: stdio
      enabled: false # not now
      future_key: kept
      stdio:
        command: "true"
        args: [-a, "b c"] # why
    # the second one
    - <<: *defaults
      name: beta
      transport: http
      http:
        url: http://127.0.0.1:1/beta
        # - name: later
        #   transport: stdio
future_block:
    - 1 # one
# the end
`

func writeEditFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "leanproxy_servers.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func readString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func newStdioServer(name string) *ServerConfig {
	return &ServerConfig{Name: name, Transport: TransportStdio, Stdio: &StdioConfig{Command: "echo"}}
}

// Each edit changes its own lines only.
func TestEditServers_KeepsTheRest(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		edit func(*ServerList) error
		want func(string) string
	}{
		"nothing": {func(*ServerList) error { return nil }, func(s string) string { return s }},
		"disable, key absent": {
			func(l *ServerList) error { return l.SetEnabled("beta", false) },
			func(s string) string {
				return strings.Replace(s, "name: beta\n", "name: beta\n      enabled: false\n", 1)
			},
		},
		"enable, key present": {
			func(l *ServerList) error { return l.SetEnabled("alpha", true) },
			func(s string) string { return strings.Replace(s, "enabled: false #", "enabled: true #", 1) },
		},
		"remove": {
			func(l *ServerList) error { return l.Remove("alpha") },
			func(s string) string {
				i, j := strings.Index(s, "    # the first one"), strings.Index(s, "    # the second one")
				return s[:i] + s[j:]
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeEditFixture(t, editFixture)
			require.NoError(t, EditServers(ctx, path, tc.edit))
			assert.Equal(t, tc.want(editFixture), readString(t, path))
			fi, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0600), fi.Mode().Perm())
			left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".leanproxy-*"))
			assert.Empty(t, left, "temp files left behind")
		})
	}
}

func TestEditServers_AddAndReplace(t *testing.T) {
	ctx := context.Background()
	path := writeEditFixture(t, editFixture)
	require.NoError(t, EditServers(ctx, path, func(l *ServerList) error { return l.Add(newStdioServer("gamma")) }))
	require.NoError(t, EditServers(ctx, path, func(l *ServerList) error { return l.Replace(newStdioServer("alpha")) }))

	got := readString(t, path)
	for _, want := range []string{"# my config", "# before servers on purpose", "x-future: {kept: true}", "# the first one", "future_key: kept", "# the second one", "<<: *defaults", "- 1 # one", "# the end"} {
		assert.Contains(t, got, want)
	}
	assert.NotContains(t, got, "# why", "the replaced settings are gone")
	cfg, err := LoadConfig(ctx, path)
	require.NoError(t, err)
	var names []string
	for _, s := range cfg.Servers {
		names = append(names, s.Name)
	}
	assert.Equal(t, []string{"alpha", "beta", "gamma"}, names)
	assert.Equal(t, "echo", cfg.Servers[0].Stdio.Command)
}

// A refused edit leaves the file as it was, byte for byte.
func TestEditServers_RefusedEditsWriteNothing(t *testing.T) {
	ctx := context.Background()
	bad := newStdioServer("bad")
	bad.Timeout = "soon"
	stop := errors.New("stop")
	for name, tc := range map[string]struct {
		content string
		edit    func(*ServerList) error
		want    string
	}{
		"edit fails":         {editFixture, func(*ServerList) error { return stop }, "stop"},
		"add a taken name":   {editFixture, func(l *ServerList) error { return l.Add(newStdioServer("beta")) }, `"beta" already exists`},
		"unknown to enable":  {editFixture, func(l *ServerList) error { return l.SetEnabled("nope", true) }, `"nope" not found`},
		"unknown to remove":  {editFixture, func(l *ServerList) error { return l.Remove("nope") }, `"nope" not found`},
		"unknown to replace": {editFixture, func(l *ServerList) error { return l.Replace(newStdioServer("nope")) }, `"nope" not found`},
		"would not load":     {editFixture, func(l *ServerList) error { return l.Add(bad) }, "nothing was written"},
		"not YAML":           {"servers: [", func(*ServerList) error { return nil }, "left untouched"},
		"two documents":      {"servers: []\n---\nmore: 1\n", func(*ServerList) error { return nil }, "more than one YAML document"},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeEditFixture(t, tc.content)
			err := EditServers(ctx, path, tc.edit)
			require.ErrorContains(t, err, tc.want)
			assert.Equal(t, tc.content, readString(t, path))
			left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".leanproxy-*"))
			assert.Empty(t, left)
		})
	}
}

func TestEditServers_NewFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "leanproxy_servers.yaml")
	require.NoError(t, EditServers(context.Background(), path, func(l *ServerList) error { return l.Add(newStdioServer("a")) }))
	cfg, err := LoadConfig(context.Background(), path)
	require.NoError(t, err)
	assert.Equal(t, "1.0", cfg.Version)
	require.Len(t, cfg.Servers, 1)
	require.NoError(t, EditServers(context.Background(), path, func(l *ServerList) error { return l.Remove("a") }))
	assert.Contains(t, readString(t, path), "servers: []")
}

// A config that is a symbolic link (dotfiles) stays one.
func TestEditServers_FollowsASymlink(t *testing.T) {
	target := writeEditFixture(t, editFixture)
	link := filepath.Join(t.TempDir(), "leanproxy_servers.yaml")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	require.NoError(t, EditServers(context.Background(), link, func(l *ServerList) error { return l.Remove("alpha") }))
	fi, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&os.ModeSymlink, "the link was replaced by a file")
	assert.NotContains(t, readString(t, target), "alpha")
}
