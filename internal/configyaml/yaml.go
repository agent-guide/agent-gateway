// Package configyaml converts JSON-backed gateway configuration to and from YAML.
package configyaml

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"

	"gopkg.in/yaml.v3"
)

// Decode builds a JSON-compatible tree without rounding numeric scalars.
func Decode(data []byte) (any, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	return yamlJSONNode(&document, 0)
}

func yamlJSONNode(n *yaml.Node, depth int) (any, error) {
	if depth > 128 {
		return nil, fmt.Errorf("bundle YAML nesting exceeds limit")
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) != 1 {
			return nil, fmt.Errorf("empty YAML document")
		}
		return yamlJSONNode(n.Content[0], depth+1)
	case yaml.MappingNode:
		m := map[string]any{}
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
				return nil, fmt.Errorf("bundle keys must be strings")
			}
			if _, exists := m[k.Value]; exists {
				return nil, fmt.Errorf("duplicate YAML key")
			}
			v, err := yamlJSONNode(n.Content[i+1], depth+1)
			if err != nil {
				return nil, err
			}
			m[k.Value] = v
		}
		return m, nil
	case yaml.SequenceNode:
		a := []any{}
		for _, c := range n.Content {
			v, err := yamlJSONNode(c, depth+1)
			if err != nil {
				return nil, err
			}
			a = append(a, v)
		}
		return a, nil
	case yaml.AliasNode:
		return nil, fmt.Errorf("YAML aliases unsupported in configuration")
	case yaml.ScalarNode:
		switch n.Tag {
		case "!!int", "!!float":
			s := strings.ReplaceAll(n.Value, "_", "")
			if json.Valid([]byte(s)) {
				return json.Number(s), nil
			}
			if n.Tag == "!!int" {
				if i, ok := new(big.Int).SetString(s, 0); ok {
					return json.Number(i.String()), nil
				}
			}
			return nil, fmt.Errorf("non-JSON YAML number")
		default:
			var v any
			if err := n.Decode(&v); err != nil {
				return nil, err
			}
			return v, nil
		}
	}
	return nil, fmt.Errorf("unsupported YAML node")
}

// Encode follows JSON tags and custom marshalers, including json.RawMessage.
// If supplied, prepare can edit the private JSON tree before YAML emission.
func Encode(value any, prepare func(any)) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var raw any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&raw); err != nil {
		return nil, err
	}
	if prepare != nil {
		prepare(raw)
	}
	return yaml.Marshal(yamlNumbers(raw))
}

// yamlNumber emits the original JSON number as a numeric YAML scalar rather
// than allowing a float64 conversion or quoting json.Number as a string.
type yamlNumber string

func (n yamlNumber) MarshalYAML() (any, error) {
	tag := "!!int"
	if strings.ContainsAny(string(n), ".eE") {
		tag = "!!float"
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: string(n)}, nil
}

func yamlNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		return yamlNumber(x.String())
	case map[string]any:
		for key, child := range x {
			x[key] = yamlNumbers(child)
		}
	case []any:
		for i, child := range x {
			x[i] = yamlNumbers(child)
		}
	}
	return v
}
