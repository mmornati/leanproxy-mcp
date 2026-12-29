package migrate

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// BackupSuffix is appended to a config file's name for the copy kept of its
// previous content when AppendServers rewrites it.
const BackupSuffix = ".bak"

// AppendServers adds servers to the `servers:` list of the config file at
// path and leaves everything else in the file as it is.
//
// The file is edited as a YAML node tree, not through the Config struct:
// every other section (bouncer, policy, security, injection, registry, ...),
// keys this version does not know, and comments all survive. Only the
// formatting is normalized (indentation, quoting style), since the tree is
// re-encoded.
//
// An existing file that does not parse as YAML, or whose top level is not a
// mapping, or whose `servers` is not a list, is never overwritten: the call
// fails and the file is untouched. When the file existed its previous
// content is kept next to it as path+BackupSuffix (0600). The write itself
// is atomic (temp file in the same directory, fsync, rename; 0600).
//
// Before anything is replaced the merged file is loaded with LoadConfig,
// the same code the proxy starts with: a result that would not load (an
// invalid server, a bad duration) is never written.
//
// It returns whether a backup was written.
func AppendServers(ctx context.Context, path string, servers []*ServerConfig) (backedUp bool, err error) {
	if path == "" {
		return false, fmt.Errorf("empty config path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, fmt.Errorf("create config directory: %w", err)
	}

	previous, err := os.ReadFile(path) // #nosec G304 -- the operator's own config path
	existed := err == nil
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read existing config: %w", err)
	}

	data, err := appendServersYAML(previous, servers)
	if err != nil {
		if existed {
			return false, fmt.Errorf("existing config %s was left untouched: %w", path, err)
		}
		return false, err
	}

	// Write the merged config next to the target and load it the way the
	// proxy will. Only a file that loads replaces the target.
	tmpName, err := writeTempFile(path, data)
	if err != nil {
		return false, fmt.Errorf("write config: %w", err)
	}
	if _, err := loadConfig(ctx, tmpName, false); err != nil {
		_ = os.Remove(tmpName)
		if existed {
			if _, prevErr := LoadConfig(ctx, path); prevErr != nil {
				return false, fmt.Errorf("existing config %s does not load and was left untouched (fix it, then run the import again): %w", path, prevErr)
			}
		}
		return false, fmt.Errorf("the config with the new servers would not load, so nothing was written: %w", err)
	}

	if existed {
		if err := writeFileAtomic(path+BackupSuffix, previous); err != nil {
			_ = os.Remove(tmpName)
			return false, fmt.Errorf("back up existing config: %w", err)
		}
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return existed, fmt.Errorf("write config: %w", err)
	}
	return existed, nil
}

// appendServersYAML returns previous (a YAML document, possibly empty) with
// servers appended to its top-level `servers` sequence.
func appendServersYAML(previous []byte, servers []*ServerConfig) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(previous, &doc); err != nil {
		return nil, fmt.Errorf("it is not valid YAML: %w", err)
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

	for _, sc := range servers {
		var n yaml.Node
		if err := n.Encode(sc); err != nil {
			return nil, fmt.Errorf("encode server %q: %w", sc.Name, err)
		}
		seq.Content = append(seq.Content, &n)
	}

	var buf bytes.Buffer
	buf.Write(prefix)
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(4)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}

	// The result must still load: refuse to write something we could not
	// read back.
	var check Config
	if err := yaml.Unmarshal(buf.Bytes(), &check); err != nil {
		return nil, fmt.Errorf("the merged config would not parse: %w", err)
	}
	return buf.Bytes(), nil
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
