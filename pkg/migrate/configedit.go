package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"

	"gopkg.in/yaml.v3"
)

// BackupSuffix is appended to a config file's name for the copy kept of its
// previous content when AppendServers rewrites it.
const BackupSuffix = ".bak"

// EditServers changes the `servers:` list of the config file at path and
// leaves everything else in the file as it is. It is, with AppendServers,
// the only writer of the config file.
//
// The file is edited as a YAML node tree, not through the Config struct:
// every other section (bouncer, policy, security, injection, registry, ...),
// keys this version does not know, their order, and comments all survive.
// Only the formatting is normalized (indentation, blank lines), since the
// tree is re-encoded.
//
// A missing file is created. An existing one that does not parse as YAML,
// or whose top level is not a mapping, or whose `servers` is not a list, is
// never overwritten: the call fails and the file is untouched, as it is
// when edit returns an error (returned as is). The write itself is atomic
// (temp file in the same directory, fsync, rename; 0600); a path that is a
// symbolic link stays one, and the file it names is replaced.
//
// Before anything is replaced the new file is loaded with the code the
// proxy starts with: a result that would not load (an invalid server, a bad
// duration) is never written.
func EditServers(ctx context.Context, path string, edit func(*ServerList) error) error {
	_, err := editServers(ctx, path, false, edit)
	return err
}

// AppendServers adds servers to the config file at path, like EditServers.
// When the file existed its previous content is kept next to it as
// path+BackupSuffix (0600). It returns whether a backup was written.
func AppendServers(ctx context.Context, path string, servers []*ServerConfig) (backedUp bool, err error) {
	return editServers(ctx, path, true, func(l *ServerList) error {
		for _, sc := range servers {
			if err := l.add(sc); err != nil {
				return err
			}
		}
		return nil
	})
}

func editServers(ctx context.Context, path string, backup bool, edit func(*ServerList) error) (backedUp bool, err error) {
	if path == "" {
		return false, fmt.Errorf("empty config path")
	}
	target, err := followLink(path)
	if err != nil {
		return false, fmt.Errorf("resolve config path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return false, fmt.Errorf("create config directory: %w", err)
	}

	previous, err := os.ReadFile(target) // #nosec G304 -- the operator's own config path
	existed := err == nil
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read existing config: %w", err)
	}

	doc, err := parseServerList(previous)
	if err != nil {
		if existed {
			return false, fmt.Errorf("existing config %s was left untouched: %w", path, err)
		}
		return false, err
	}
	if err := edit(doc.list); err != nil {
		return false, err
	}
	data, err := doc.encode()
	if err != nil {
		if existed {
			return false, fmt.Errorf("existing config %s was left untouched: %w", path, err)
		}
		return false, err
	}

	// Write the new config next to the target and load it the way the
	// proxy will. Only a file that loads replaces the target.
	tmpName, err := writeTempFile(target, data)
	if err != nil {
		return false, fmt.Errorf("write config: %w", err)
	}
	if _, err := loadConfig(ctx, tmpName, false); err != nil {
		_ = os.Remove(tmpName)
		if existed {
			if _, prevErr := loadConfig(ctx, target, false); prevErr != nil {
				return false, fmt.Errorf("existing config %s does not load and was left untouched (fix it, then try again): %w", path, prevErr)
			}
		}
		return false, fmt.Errorf("the changed config would not load, so nothing was written: %w", err)
	}

	if existed && backup {
		if err := writeFileAtomic(path+BackupSuffix, previous); err != nil {
			_ = os.Remove(tmpName)
			return false, fmt.Errorf("back up existing config: %w", err)
		}
		backedUp = true
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return backedUp, fmt.Errorf("write config: %w", err)
	}
	return backedUp, nil
}

// followLink returns the file a write to path must replace: path itself, or
// what it points to when it is a symbolic link (a config kept in a dotfiles
// repository), also when that file does not exist yet.
func followLink(path string) (string, error) {
	for range 40 {
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			if os.IsNotExist(err) {
				err = nil
			}
			return path, err
		}
		link, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(path), link)
		}
		path = link
	}
	return "", fmt.Errorf("too many symbolic links")
}

// configDoc is a config file being edited.
type configDoc struct {
	prefix []byte // text of a file that held only comments
	node   yaml.Node
	list   *ServerList
}

// ServerList is the `servers:` list of a config file being edited.
type ServerList struct {
	seq *yaml.Node
}

// find returns the position of the server called name, or -1.
func (l *ServerList) find(name string) int {
	for i, item := range l.seq.Content {
		if item.Kind == yaml.AliasNode {
			item = item.Alias
		}
		if item.Kind != yaml.MappingNode {
			continue
		}
		if v := mappingValue(item, "name"); v != nil && v.Value == name {
			return i
		}
	}
	return -1
}

// Add appends sc; a server of that name must not exist.
func (l *ServerList) Add(sc *ServerConfig) error {
	if l.find(sc.Name) >= 0 {
		return fmt.Errorf("server %q already exists", sc.Name)
	}
	return l.add(sc)
}

func (l *ServerList) add(sc *ServerConfig) error {
	n, err := serverNode(sc)
	if err != nil {
		return err
	}
	l.seq.Content = append(l.seq.Content, n)
	return nil
}

// Replace puts sc in the place of the server of the same name. The comments
// above and below the entry stay, and so do keys this version does not
// know; every other setting is the one of sc.
func (l *ServerList) Replace(sc *ServerConfig) error {
	i := l.find(sc.Name)
	if i < 0 {
		return fmt.Errorf("server %q not found", sc.Name)
	}
	n, err := serverNode(sc)
	if err != nil {
		return err
	}
	old := l.seq.Content[i]
	n.HeadComment, n.FootComment = old.HeadComment, old.FootComment
	if old.Kind == yaml.MappingNode {
		if len(old.Content) > 0 && len(n.Content) > 0 {
			n.Content[0].HeadComment = old.Content[0].HeadComment
		}
		known := yamlFields(reflect.TypeOf(ServerConfig{}))
		for k := 0; k+1 < len(old.Content); k += 2 {
			key := old.Content[k]
			if _, ok := known[key.Value]; !ok && key.Tag != "!!merge" {
				n.Content = append(n.Content, key, old.Content[k+1])
			}
		}
	}
	l.seq.Content[i] = n
	return nil
}

// Remove deletes the server called name.
func (l *ServerList) Remove(name string) error {
	i := l.find(name)
	if i < 0 {
		return fmt.Errorf("server %q not found", name)
	}
	l.seq.Content = append(l.seq.Content[:i], l.seq.Content[i+1:]...)
	return nil
}

// SetEnabled sets the `enabled` key of the server called name.
func (l *ServerList) SetEnabled(name string, enabled bool) error {
	i := l.find(name)
	if i < 0 {
		return fmt.Errorf("server %q not found", name)
	}
	item := l.seq.Content[i]
	if item.Kind != yaml.MappingNode {
		return fmt.Errorf("server %q is a YAML alias, which cannot be changed on its own", name)
	}
	value := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(enabled)}
	for k := 0; k+1 < len(item.Content); k += 2 {
		if item.Content[k].Value == "enabled" {
			value.LineComment = item.Content[k+1].LineComment
			item.Content[k+1] = value
			return nil
		}
		if item.Content[k].Value == "name" {
			i = k + 2
		}
	}
	item.Content = slices.Insert(item.Content, i, scalarNode("enabled"), value)
	return nil
}

func serverNode(sc *ServerConfig) (*yaml.Node, error) {
	var n yaml.Node
	if err := n.Encode(sc); err != nil {
		return nil, fmt.Errorf("encode server %q: %w", sc.Name, err)
	}
	return &n, nil
}

// parseServerList reads previous (a YAML document, possibly empty) and finds
// its top-level `servers` sequence, creating it when it is missing.
func parseServerList(previous []byte) (*configDoc, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(previous))
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("it is not valid YAML: %w", err)
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		// Only the first is read: writing it back would drop the others.
		return nil, fmt.Errorf("it holds more than one YAML document")
	}

	// An empty file, or one that holds only comments, has no document
	// node: start a new mapping and keep the old text in front of it.
	var prefix []byte
	if doc.Kind == 0 || len(doc.Content) == 0 {
		if len(bytes.TrimSpace(previous)) > 0 {
			prefix = append(bytes.TrimRight(previous, "\n"), '\n')
		}
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		*root = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", HeadComment: root.HeadComment, FootComment: root.FootComment}
	}
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("its top level is not a mapping")
	}

	seq := mappingValue(root, "servers")
	switch {
	case seq == nil:
		if mappingValue(root, "version") == nil {
			root.Content = append([]*yaml.Node{scalarNode("version"), {Kind: yaml.ScalarNode, Tag: "!!str", Value: "1.0", Style: yaml.DoubleQuotedStyle}}, root.Content...)
		}
		seq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content, scalarNode("servers"), seq)
	case seq.Kind == yaml.ScalarNode && seq.Tag == "!!null":
		// "servers:" with nothing after it.
		*seq = yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", HeadComment: seq.HeadComment, LineComment: seq.LineComment, FootComment: seq.FootComment}
	case seq.Kind == yaml.AliasNode:
		return nil, fmt.Errorf("its `servers` key is a YAML alias, which cannot be extended safely")
	case seq.Kind != yaml.SequenceNode:
		return nil, fmt.Errorf("its `servers` key is not a list")
	}
	// A flow sequence ("servers: []") cannot hold block mappings readably.
	seq.Style &^= yaml.FlowStyle

	return &configDoc{prefix: prefix, node: doc, list: &ServerList{seq: seq}}, nil
}

func (d *configDoc) encode() ([]byte, error) {
	var buf bytes.Buffer
	buf.Write(d.prefix)
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(4)
	plainMergeKeys(&d.node)
	if err := enc.Encode(&d.node); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	return buf.Bytes(), nil
}

// plainMergeKeys makes the encoder write "<<:" as it was read, not as
// "!!merge <<:".
func plainMergeKeys(n *yaml.Node) {
	if n.Tag == "!!merge" {
		n.Tag = ""
	}
	for _, c := range n.Content {
		plainMergeKeys(c)
	}
}

// mappingValue returns the value node of key in a mapping node, or nil.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Kind == yaml.ScalarNode && m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func scalarNode(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v}
}

// writeFileAtomic writes data to path with 0600 permissions through a temp
// file in the same directory, fsynced and renamed over the target.
func writeFileAtomic(path string, data []byte) error {
	tmpName, err := writeTempFile(path, data)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// writeTempFile writes data (0600, fsynced) to a new temp file in the
// directory of path and returns its name. The name ends in ".yaml" so the
// file can be loaded as a config before it is renamed into place.
func writeTempFile(path string, data []byte) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".leanproxy-*.tmp.yaml")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	fail := func(err error) (string, error) {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(0600); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return tmpName, nil
}
