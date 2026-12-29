package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
)

// Workflow files and -P (including JSON) use the same parameterized YAML loader.
func LoadFile(path string) (*Object, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return document{path: filepath.Clean(path)}.readDocument(file, false)
}

// LoadProjectFile confines runtime call> resolution, including symlinks.
// Each !include is further confined to its own including directory.
func LoadProjectFile(project, name string) (*Object, error) {
	return document{}.readRelative(project, name)
}

// A FIFO substituted for a definition or include must not stall a reload
// (and shutdown) waiting for a writer. Inspect the opened file, not a path.
func (d document) readRelative(dir, name string) (*Object, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	root.Close()
	if err != nil {
		return nil, err
	}
	d.path = filepath.Join(dir, name)
	return d.readDocument(file, true)
}

type document struct {
	path      string
	stack     []os.FileInfo
	remaining *int // shared across the entire load, including sibling files
	expanding bool // this file or an ancestor contains aliases
	dataOnly  bool // non-workflow templates cannot open includes
}

func (d document) readDocument(file *os.File, regular bool) (*Object, error) {
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if regular && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: expected a regular file", d.path)
	}
	for _, parent := range d.stack {
		if os.SameFile(info, parent) {
			return nil, fmt.Errorf("%s: recursive !include", d.path)
		}
	}
	d.stack = append(d.stack, info)
	return d.readYAML(file)
}

// LoadWorkflowSource gives an in-memory definition a location for diagnostics
// and relative includes without creating or replacing a project file.
func LoadWorkflowSource(r io.Reader, path string, isJSON bool) (*Object, error) {
	if !isJSON {
		return document{path: path}.readYAML(r)
	}
	value, err := decodeJSON(r, true)
	if err != nil {
		return nil, fmt.Errorf("Failed to parse response as JSON: %w", err)
	}
	body, ok := value.(*Object)
	if !ok {
		return nil, errors.New("expected a JSON workflow object")
	}
	return body, nil
}

// LoadYAMLData reads a single mapping without workflow file directives.
func LoadYAMLData(r io.Reader) (*Object, error) {
	return document{dataOnly: true}.readYAML(r)
}

func (d document) readYAML(r io.Reader) (*Object, error) {
	dec := yaml.NewDecoder(r)
	var doc, extra yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: reading YAML: %w", d.path, err)
	}
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("%s: expected a single YAML document", d.path)
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode || root.Tag != "!!map" {
		return nil, fmt.Errorf("%s:%d: expected an object", d.path, root.Line)
	}
	size, err := d.link(root, make(map[*yaml.Node]yamlSize))
	if err != nil {
		return nil, err
	}
	if d.remaining == nil {
		remaining := maxYAMLExpansion
		d.remaining = &remaining
	}
	d.expanding = d.expanding || size.depth > 0
	if d.expanding {
		// Charge each file too: a small alias can repeat an entire include tree.
		*d.remaining -= size.cost + 4096
		if *d.remaining < 0 {
			return nil, fmt.Errorf("%s: YAML alias expansion limit exceeded", d.path)
		}
	}
	return d.mapping(root)
}

const maxYAMLExpansion = 16 << 20

type yamlSize struct {
	cost  int // scalar bytes plus a fixed charge per expanded node
	depth int // alias edges, not ordinary YAML nesting
}

// go-yaml resolves names to nodes, including references to open ancestors.
// Link only completed anchors, measuring the expanded tree in one pass over
// the source. Share syntax, not Objects: a dotted -p can mutate one copy.
func (d document) link(node *yaml.Node, anchors map[*yaml.Node]yamlSize) (yamlSize, error) {
	size := yamlSize{cost: 64 + len(node.Value)}
	var seen map[string]bool
	if node.Kind == yaml.MappingNode {
		seen = make(map[string]bool, len(node.Content)/2)
	}
	for i, child := range node.Content {
		var part yamlSize
		if child.Kind == yaml.AliasNode {
			var ok bool
			part, ok = anchors[child.Alias]
			if !ok {
				return size, fmt.Errorf("%s:%d: recursive YAML alias", d.path, child.Line)
			}
			part.depth++
			child = child.Alias
			node.Content[i] = child
		} else {
			var err error
			part, err = d.link(child, anchors)
			if err != nil {
				return size, err
			}
		}
		size.cost += part.cost
		size.depth = max(size.depth, part.depth)
		if size.depth > 64 || size.depth > 0 && size.cost > maxYAMLExpansion {
			return size, fmt.Errorf("%s:%d: YAML alias expansion limit exceeded", d.path, child.Line)
		}
		// Check the original pairs, not collisions between merge sources.
		if seen != nil && i%2 == 0 && child.Tag != "!include" {
			if child.Kind != yaml.ScalarNode || child.Tag != "!!str" && child.Tag != "!!merge" {
				return size, fmt.Errorf("%s:%d: unsupported key type %s", d.path, child.Line, child.Tag)
			}
			if seen[child.Value] {
				return size, fmt.Errorf("%s:%d: Duplicated keys: [%s]", d.path, child.Line, child.Value)
			}
			seen[child.Value] = true
		}
	}
	if node.Anchor != "" {
		anchors[node] = size
	}
	return size, nil
}

func (d document) include(name string) (*Object, error) {
	if !filepath.IsLocal(name) || len(d.stack) >= 64 {
		return nil, errors.New("expected a relative file below the including directory (maximum depth 64)")
	}
	return d.readRelative(filepath.Dir(d.path), name)
}

// SnakeYAML flattens pairs before Digdag evaluates !include. The first
// occurrence fixes the position. Only the destination's own keys can
// replace a value, and they replace the entire value, not its children.
type yamlMerge struct {
	pairs []*yaml.Node
	index map[any]int
}

func (m *yamlMerge) add(node *yaml.Node, destination bool) error {
	if node.Kind != yaml.MappingNode || node.Tag != "!!map" {
		return fmt.Errorf("expected a mapping for YAML merge at line %d", node.Line)
	}
	for i := 0; i < len(node.Content); {
		key, value := node.Content[i], node.Content[i+1]
		if key.Tag == "!!merge" {
			if value.Kind == yaml.SequenceNode && value.Tag == "!!seq" {
				for _, source := range value.Content {
					if err := m.add(source, false); err != nil {
						return err
					}
				}
			} else if err := m.add(value, false); err != nil {
				return err
			}
			// SnakeYAML 1.23 consumes nested merge directives in inline
			// sources. An already constructed anchor instead has flat pairs.
			if destination {
				i += 2
			} else {
				node.Content = append(node.Content[:i], node.Content[i+2:]...)
			}
			continue
		}
		var id any = key.Value
		if key.Tag == "!include" {
			id = key // distinct directives, even with the same filename
		}
		if pos, ok := m.index[id]; !ok {
			m.index[id] = len(m.pairs)
			m.pairs = append(m.pairs, key, value)
		} else if destination {
			m.pairs[pos], m.pairs[pos+1] = key, value
		}
		i += 2
	}
	return nil
}

func (d document) flatten(node *yaml.Node) error {
	var merge *yaml.Node
	var last map[*yaml.Node]int
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		if key.Tag == "!!merge" {
			merge = key
		} else if key.Tag == "!include" && key.Anchor != "" {
			if last == nil {
				last = make(map[*yaml.Node]int)
			}
			last[key] = i
		}
	}
	// Each !include gets a unique key in Java. Aliasing the tag itself
	// repeats that key: only its last literal pair survives, at that position.
	if last != nil {
		pairs := node.Content[:0]
		for i := 0; i < len(node.Content); i += 2 {
			if last[node.Content[i]] <= i {
				pairs = append(pairs, node.Content[i], node.Content[i+1])
			}
		}
		node.Content = pairs
	}
	if merge != nil {
		m := yamlMerge{index: make(map[any]int)}
		if err := m.add(node, true); err != nil {
			return fmt.Errorf("%s:%d: %w", d.path, merge.Line, err)
		}
		node.Content = m.pairs
	}
	return nil
}

func (d document) mapping(node *yaml.Node) (*Object, error) {
	if err := d.flatten(node); err != nil {
		return nil, err
	}
	out := &Object{}
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Tag == "!include" {
			if d.dataOnly {
				return nil, errors.New("!include is not allowed in a data file")
			}
			if key.Kind != yaml.ScalarNode || key.Value != "" || value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
				return nil, fmt.Errorf("%s:%d: expected !include : filename", d.path, key.Line)
			}
			included, err := d.include(value.Value)
			if err != nil {
				return nil, fmt.Errorf("%s:%d: !include: %w", d.path, key.Line, err)
			}
			out.merge(included)
			continue
		}
		v, err := d.value(value)
		if err != nil {
			return nil, err
		}
		// Unlike an incoming include, a later literal replaces the whole value.
		out.put(Field{Key: key.Value, Value: v, File: d.path, Line: key.Line})
	}
	return out, nil
}

func (d document) value(node *yaml.Node) (any, error) {
	switch {
	case node.Kind == yaml.MappingNode && node.Tag == "!!map":
		return d.mapping(node)
	case node.Kind == yaml.SequenceNode && node.Tag == "!!seq":
		values := make([]any, len(node.Content))
		for i, item := range node.Content {
			v, err := d.value(item)
			if err != nil {
				return nil, err
			}
			values[i] = v
		}
		return values, nil
	case node.Kind == yaml.ScalarNode:
		v, err := scalar(node)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", d.path, node.Line, err)
		}
		return v, nil
	}
	return nil, fmt.Errorf("%s:%d: unsupported YAML tag %q", d.path, node.Line, node.Tag)
}

// YamlTagResolver differs from go-yaml for timestamps, uppercase booleans,
// octal notation, and zero-prefixed decimals (including plain 0.5).
var integer = regexp.MustCompile(`^[-+]?(0b[01_]+|0[0-7_]+|0|[1-9][0-9_]*|0x[0-9a-fA-F_]+)$`)
var decimal = regexp.MustCompile(`^[-+]?(\.[0-9]+|[1-9][0-9_]*(\.[0-9_]*)?)([eE][-+]?[0-9]+)?$`)

func scalar(node *yaml.Node) (any, error) {
	s := node.Value
	switch node.Tag {
	case "!!str", "!!timestamp":
		return s, nil
	case "!!null":
		return nil, nil
	case "!!bool":
		switch s {
		case "true", "True":
			return true, nil
		case "false", "False":
			return false, nil
		}
	case "!!int", "!!float":
		if integer.MatchString(s) {
			n, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 0, 64)
			if err != nil {
				return nil, errors.New("invalid or out-of-range integer")
			}
			return n, nil
		}
		if decimal.MatchString(s) {
			f, err := strconv.ParseFloat(strings.ReplaceAll(s, "_", ""), 64)
			if err != nil {
				return nil, errors.New("invalid or out-of-range decimal")
			}
			return f, nil
		}
		switch strings.ToLower(s) {
		case ".inf", "+.inf":
			return "Infinity", nil
		case "-.inf":
			return "-Infinity", nil
		case ".nan":
			return "NaN", nil
		}
	default:
		return nil, fmt.Errorf("unsupported YAML tag %q", node.Tag)
	}
	return s, nil
}
