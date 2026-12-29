package migrate

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestUnknownConfigKeys(t *testing.T) {
	got := unknownConfigKeys([]byte(`version: "1.0"
servers:
  - name: a
    transport: stdio
    comand: x
    stdio:
      command: x
      cdw: /tmp
  - name: b
    transport: stdio
    command: y
    url: https://example.com
polcy:
  rules: []
server:
  http:
    max_session: 3
zzzzzzzzzzzz: 1
`))
	assert.Equal(t, []unknownKey{
		{"servers[0].comand", 5, ""},
		{"servers[0].stdio.cdw", 8, "cwd"},
		{"servers[1].command", 11, "stdio.command"},
		{"servers[1].url", 12, "http.url"},
		{"polcy", 13, "policy"},
		{"server.http.max_session", 17, "max_sessions"},
		{"zzzzzzzzzzzz", 18, ""},
	}, got)
}

// Extension points, the operator's own keys, free-form maps and retired
// keys (which have their own warning) are not unknown keys.
func TestUnknownConfigKeys_KnownPlaces(t *testing.T) {
	assert.Empty(t, unknownConfigKeys([]byte(`
x-notes: {anything: 1}
defaults: &defaults
  timeout: 10s
servers:
  - <<: *defaults
    name: a
    transport: http
    http:
      url: https://example.com
      headers: {X-Anything: v}
tool_search:
  synonyms: {pr: pull request}
namespaces:
  team: {servers: [a]}
server: {host: 127.0.0.1, port: 8080, max_connections: 4}
bouncer: {sidecar_always_call: true}
cache: {vector_store: {backend: qdrant}}
federation: {peers: []}
optimization: {lazy_loading: {enabled: true}}
`)))
	assert.Empty(t, unknownConfigKeys(nil))
	assert.Empty(t, unknownConfigKeys([]byte("# only a comment\n")))
	assert.Empty(t, unknownConfigKeys([]byte("- a\n- b\n")))
	assert.Empty(t, unknownConfigKeys([]byte("a: [")))
}

// fill sets every field of v to a non-empty value, so that marshaling it
// writes every key.
func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem())
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Field(i).CanSet() {
				fill(v.Field(i))
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		k, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(k)
		fill(e)
		v.SetMapIndex(k, e)
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(1)
	case reflect.Float64:
		v.SetFloat(1)
	}
}

// Every key this version writes itself is known.
func TestUnknownConfigKeys_NoneInAFullConfig(t *testing.T) {
	var cfg Config
	fill(reflect.ValueOf(&cfg).Elem())
	data, err := yaml.Marshal(&cfg)
	require.NoError(t, err)
	require.Greater(t, strings.Count(string(data), "\n"), 100, "the config was not filled")
	assert.Empty(t, unknownConfigKeys(data))
}

func TestLoadConfig_WarnsOnceAboutAnUnknownKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leanproxy_servers.yaml")
	require.NoError(t, os.WriteFile(path, []byte("servers: []\nbounser:\n  enabled: false\n"), 0600))
	logs := captureDefaultLogs(t)
	for i := 0; i < 3; i++ {
		_, err := LoadConfig(context.Background(), path)
		require.NoError(t, err, "an unknown key never fails a load")
	}
	out := logs.String()
	assert.Equal(t, 1, strings.Count(out, "unknown config key is ignored"), out)
	for _, want := range []string{"key=bounser", "file=" + path, "line=2", "did_you_mean=bouncer"} {
		assert.Contains(t, out, want)
	}
}
