package machinespec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	MaxYAMLBytes = 1 << 20
	maxYAMLDepth = 32
)

// DecodeYAML reads a single YAML document, preserving JSON Merge Patch nulls.
// Decode and ValidatePatch apply field validation to the returned JSON.
func DecodeYAML(source io.Reader) (json.RawMessage, error) {
	input, err := io.ReadAll(io.LimitReader(source, MaxYAMLBytes+1))
	if err != nil {
		return nil, err
	}
	if len(input) > MaxYAMLBytes {
		return nil, errors.New("Spec YAML exceeds 1 MiB")
	}

	decoder := yaml.NewDecoder(bytes.NewReader(input))
	var root yaml.Node
	if err := decoder.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("Spec YAML is empty")
		}
		return nil, fmt.Errorf("invalid Spec YAML: %w", err)
	}
	if len(root.Content) != 1 || root.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("Spec YAML must be a mapping")
	}
	if err := decoder.Decode(&yaml.Node{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("Spec YAML must contain one document")
	}

	value, err := jsonYAMLValue(root.Content[0], 0)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func jsonYAMLValue(node *yaml.Node, depth int) (any, error) {
	if depth > maxYAMLDepth {
		return nil, yamlLineError(node, "nesting exceeds 32 levels")
	}
	if node.Anchor != "" || node.Kind == yaml.AliasNode || node.Style&yaml.TaggedStyle != 0 {
		return nil, yamlLineError(node, "anchors, aliases, and explicit tags are unsupported")
	}

	switch node.Kind {
	case yaml.MappingNode:
		mapping := make(map[string]any, len(node.Content)/2)
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || key.Anchor != "" || key.Style&yaml.TaggedStyle != 0 {
				return nil, yamlLineError(key, "mapping keys must be strings")
			}
			if _, exists := mapping[key.Value]; exists {
				return nil, yamlLineError(key, "duplicate mapping key")
			}
			value, err := jsonYAMLValue(node.Content[i+1], depth+1)
			if err != nil {
				return nil, err
			}
			mapping[key.Value] = value
		}
		return mapping, nil
	case yaml.SequenceNode:
		values := make([]any, 0, len(node.Content))
		for _, child := range node.Content {
			value, err := jsonYAMLValue(child, depth+1)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		return values, nil
	case yaml.ScalarNode:
		switch node.Tag {
		case "!!str":
			return node.Value, nil
		case "!!null":
			return nil, nil
		case "!!bool", "!!int", "!!float":
			var value any
			if err := node.Decode(&value); err != nil {
				return nil, yamlLineError(node, "invalid scalar")
			}
			if number, ok := value.(float64); ok {
				if math.IsNaN(number) || math.IsInf(number, 0) {
					return nil, yamlLineError(node, "numbers must be finite")
				}
				lexeme := strconv.FormatFloat(number, 'g', -1, 64)
				if !strings.ContainsAny(lexeme, ".eE") {
					lexeme += ".0"
				}
				return json.Number(lexeme), nil
			}
			return value, nil
		default:
			return nil, yamlLineError(node, "scalar must be JSON-compatible; quote it to use a string")
		}
	}
	return nil, yamlLineError(node, "unsupported YAML value")
}

func yamlLineError(node *yaml.Node, message string) error {
	return fmt.Errorf("Spec YAML line %d, column %d: %s", node.Line, node.Column, message)
}

// ExportYAML emits only the versioned desired Spec. Environment entries are
// omitted because their values may contain credentials. Secret names remain references.
func ExportYAML(spec Spec) ([]byte, error) {
	spec.Env = nil
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(spec); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}
