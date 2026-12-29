package migrate

import (
	"crypto/sha256"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// extensionKeys are the keys the file may hold although Config has no field
// for them, by path. "namespaces" is read by `leanproxy-mcp namespace`
// (pkg/registry); server.host and server.port are a documented legacy that
// has always been ignored; the others are retired and get their own warning
// (warnDeprecatedConfigKeys). A top-level key starting with "x-", or that
// only defines a YAML anchor, is the operator's own.
var extensionKeys = map[string]bool{
	"namespaces":                  true,
	"server.host":                 true,
	"server.port":                 true,
	"federation":                  true,
	"optimization":                true,
	"cache":                       true,
	"server.max_connections":      true,
	"bouncer.sidecar_always_call": true,
}

// unknownKey is a key of the config file that nothing reads.
type unknownKey struct {
	path    string // "servers[0].stdio.comand"
	line    int
	nearest string // the closest known key at that place, "" when none is close
}

// warnedConfigs holds the files already reported, by path and content: one
// command loads the config several times, and the gateway reloads it.
var warnedConfigs sync.Map

// warnUnknownConfigKeys logs one warning for each key of data that no field
// of Config reads (a typo, or a setting of another version). It never fails
// a load.
func warnUnknownConfigKeys(path string, data []byte) {
	id := fmt.Sprintf("%s\x00%x", path, sha256.Sum256(data))
	if _, done := warnedConfigs.LoadOrStore(id, true); done {
		return
	}
	for _, k := range unknownConfigKeys(data) {
		attrs := []any{"key", k.path, "file", path, "line", k.line}
		if k.nearest != "" {
			attrs = append(attrs, "did_you_mean", k.nearest)
		}
		slog.Default().Warn("unknown config key is ignored", attrs...)
	}
}

func unknownConfigKeys(data []byte) []unknownKey {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Content) == 0 {
		return nil
	}
	var out []unknownKey
	checkKeys(doc.Content[0], reflect.TypeOf(Config{}), "", &out)
	return out
}

var yamlUnmarshalerType = reflect.TypeOf((*yaml.Unmarshaler)(nil)).Elem()

// checkKeys walks n along the type t it is decoded into and collects the
// mapping keys t has no field for. A value of a type that decodes itself,
// or whose shape does not match t (a decoding error reported elsewhere), is
// not looked into.
func checkKeys(n *yaml.Node, t reflect.Type, path string, out *[]unknownKey) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(yamlUnmarshalerType) {
		return
	}
	if n.Kind == yaml.AliasNode {
		// Reported where the anchor is defined, if that is a known place;
		// following it here would report the same line again.
		return
	}
	switch {
	case t.Kind() == reflect.Slice && n.Kind == yaml.SequenceNode:
		for i, item := range n.Content {
			checkKeys(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i), out)
		}
	case t.Kind() == reflect.Map && n.Kind == yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			checkKeys(n.Content[i+1], t.Elem(), joinKey(path, n.Content[i].Value), out)
		}
	case t.Kind() == reflect.Struct && n.Kind == yaml.MappingNode:
		fields := yamlFields(t)
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, value := n.Content[i], n.Content[i+1]
			full := joinKey(path, key.Value)
			if ft, ok := fields[key.Value]; ok {
				checkKeys(value, ft, full, out)
				continue
			}
			if key.Tag == "!!merge" || extensionKeys[full] {
				continue
			}
			if path == "" && (strings.HasPrefix(key.Value, "x-") || value.Anchor != "") {
				continue
			}
			*out = append(*out, unknownKey{path: full, line: key.Line, nearest: nearestKey(key.Value, t)})
		}
	}
}

func joinKey(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// yamlFields maps the keys yaml.v3 accepts for struct type t to the type of
// their value.
func yamlFields(t reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, opts, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "-" {
			continue
		}
		if strings.Contains(opts, "inline") && f.Type.Kind() == reflect.Struct {
			for k, v := range yamlFields(f.Type) {
				fields[k] = v
			}
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		fields[name] = f.Type
	}
	return fields
}

// nearestKey returns the known key of struct type t that key was probably
// meant to be: one with a similar name, or one of the same name a level
// deeper ("command" on a server is "stdio.command"); "" when there is none.
func nearestKey(key string, t reflect.Type) string {
	low := strings.ToLower(key)
	fields := yamlFields(t)
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		ft := fields[name]
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() != reflect.Struct {
			continue
		}
		if _, ok := yamlFields(ft)[low]; ok && low != "enabled" {
			return name + "." + low
		}
	}
	best, bestDistance := "", max(2, len(key)/3)+1
	for _, name := range names {
		if d := levenshtein(low, name); d < bestDistance {
			best, bestDistance = name, d
		}
	}
	return best
}
