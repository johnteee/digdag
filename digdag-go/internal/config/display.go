package config

import (
	"fmt"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// YAML renders an indented CLI or task-log block without source locations.
func YAML(obj *Object, indent string) (string, error) {
	var buf strings.Builder
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	enc.CompactSeqIndent()
	if err := enc.Encode(displayNode(obj)); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	text := strings.TrimSuffix(buf.String(), "\n")
	return indent + strings.ReplaceAll(text, "\n", "\n"+indent), nil
}

// Keep declaration order and distinguish strings, integers and integral
// floats. In particular, template results that look numeric are still strings.
func displayNode(value any) *yaml.Node {
	switch v := value.(type) {
	case *Object:
		n := &yaml.Node{Kind: yaml.MappingNode, Content: make([]*yaml.Node, 2*len(v.Fields))}
		for i, f := range v.Fields {
			n.Content[2*i] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: f.Key}
			n.Content[2*i+1] = displayNode(f.Value)
		}
		return n
	case []any:
		n := &yaml.Node{Kind: yaml.SequenceNode, Content: make([]*yaml.Node, len(v))}
		for i, item := range v {
			n.Content[i] = displayNode(item)
		}
		return n
	case string:
		return &yaml.Node{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle, Value: v}
	case nil:
		return &yaml.Node{Kind: yaml.ScalarNode, Value: "null"}
	case float64:
		text := strconv.FormatFloat(v, 'g', -1, 64)
		if !strings.ContainsAny(text, ".e") {
			text += ".0"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Value: text}
	default:
		return &yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprint(v)}
	}
}
