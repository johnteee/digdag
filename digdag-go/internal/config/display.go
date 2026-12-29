package config

import (
	"fmt"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// YAML renders an indented CLI or task-log block without source locations.
func YAML(obj *Object, indent string) (string, error) {
	doc, err := encodeYAML(obj, false)
	if err != nil {
		return "", err
	}
	text := strings.TrimSuffix(doc, "\n")
	return indent + strings.ReplaceAll(text, "\n", "\n"+indent), nil
}

// WorkflowYAML renders a catalog definition with Jackson's key quoting and
// final newline. The CLI adds a blank line after the document.
func WorkflowYAML(obj *Object) (string, error) {
	return encodeYAML(obj, true)
}

func encodeYAML(obj *Object, workflow bool) (string, error) {
	var buf strings.Builder
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	enc.CompactSeqIndent()
	if err := enc.Encode(displayNode(obj, workflow)); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func quoteWorkflowKey(key string) bool {
	if key == "" || strings.ContainsRune("+-.0123456789", rune(key[0])) {
		return true
	}
	switch strings.ToLower(key) {
	case "y", "yes", "n", "no", "true", "false", "on", "off", "null", "~":
		return true
	}
	return false
}

// Keep declaration order and distinguish strings, integers and integral
// floats. In particular, template results that look numeric are still strings.
func displayNode(value any, workflow bool) *yaml.Node {
	switch v := value.(type) {
	case *Object:
		n := &yaml.Node{Kind: yaml.MappingNode, Content: make([]*yaml.Node, 2*len(v.Fields))}
		for i, f := range v.Fields {
			key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: f.Key}
			if workflow && quoteWorkflowKey(f.Key) {
				key.Style = yaml.DoubleQuotedStyle
			}
			n.Content[2*i] = key
			n.Content[2*i+1] = displayNode(f.Value, workflow)
		}
		return n
	case []any:
		n := &yaml.Node{Kind: yaml.SequenceNode, Content: make([]*yaml.Node, len(v))}
		for i, item := range v {
			n.Content[i] = displayNode(item, workflow)
		}
		return n
	case string:
		return &yaml.Node{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle, Value: v}
	case nil:
		return &yaml.Node{Kind: yaml.ScalarNode, Value: "null"}
	case float64:
		if workflow {
			// The catalog comes from JSON, so the number is finite.
			text, _ := JSON(v)
			return &yaml.Node{Kind: yaml.ScalarNode, Value: text}
		}
		text := strconv.FormatFloat(v, 'g', -1, 64)
		if !strings.ContainsAny(text, ".e") {
			text += ".0"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Value: text}
	default:
		return &yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprint(v)}
	}
}
