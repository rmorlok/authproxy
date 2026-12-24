package common

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// DecodeBoundedYAML decodes one UTF-8 YAML document into JSON values. Along
// with the raw input limit it bounds expanded nodes, depth, and scalar bytes
// before building the JSON tree. MaxValues counts YAML keys and alias nodes
// as well as values. Mapping keys retain their scalar text, and JSON-compatible
// numbers retain their spelling and precision.
func DecodeBoundedYAML(ctx context.Context, raw []byte, limits JSONDecodeLimits, maxExpandedBytes int) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limits.MaxBytes <= 0 || limits.MaxDepth <= 0 || limits.MaxValues <= 0 || maxExpandedBytes <= 0 || len(raw) > limits.MaxBytes {
		return nil, ErrJSONDecodeLimit
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("invalid YAML encoding")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	var node yaml.Node
	if err := decoder.Decode(&node); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, errors.New("expected one YAML document")
	}
	if len(node.Content) != 1 {
		return nil, errors.New("expected a YAML value")
	}

	reader := yamlBudget{
		ctx: ctx, maxDepth: limits.MaxDepth, remainingNodes: limits.MaxValues,
		remainingScalarBytes: maxExpandedBytes, aliasTargets: make(map[*yaml.Node]bool),
	}
	if err := reader.check(node.Content[0], 0); err != nil {
		return nil, err
	}

	// The budget walk detects duplicate keys and alias cycles in one pass.
	// Decoding into a native YAML map first would repeat expansion and use
	// the YAML decoder's pairwise duplicate-key checks on wide mappings.
	value, err := yamlNodeJSONValue(node.Content[0])
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return value, nil
}

// yamlBudget counts YAML work before the lossless YAML-to-JSON conversion.
// Alias targets are visited for each use, including their keys and scalar data.
type yamlBudget struct {
	ctx                  context.Context
	maxDepth             int
	remainingNodes       int
	remainingScalarBytes int
	aliasTargets         map[*yaml.Node]bool // Targets on the current traversal path.
}

// check admits one YAML node and its reachable descendants. Depth counts
// enclosing collections and traversed aliases, bounding both recursive paths.
func (r *yamlBudget) check(node *yaml.Node, depth int) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if r.remainingNodes == 0 || depth > r.maxDepth {
		return ErrJSONDecodeLimit
	}
	r.remainingNodes--
	if node.Kind == yaml.AliasNode {
		if node.Alias == nil || r.aliasTargets[node.Alias] {
			return errors.New("recursive or invalid YAML alias")
		}
		r.aliasTargets[node.Alias] = true
		err := r.check(node.Alias, depth+1)
		delete(r.aliasTargets, node.Alias)
		return err
	}

	switch node.Kind {
	case yaml.ScalarNode:
		return r.checkScalar(node)
	case yaml.MappingNode:
		if node.ShortTag() != "!!map" {
			return errors.New("unsupported YAML mapping tag")
		}
		if depth >= r.maxDepth {
			return ErrJSONDecodeLimit
		}
		return r.checkMapping(node, depth+1)
	case yaml.SequenceNode:
		if node.ShortTag() != "!!seq" {
			return errors.New("unsupported YAML sequence tag")
		}
		if depth >= r.maxDepth {
			return ErrJSONDecodeLimit
		}
		for _, child := range node.Content {
			if err := r.check(child, depth+1); err != nil {
				return err
			}
		}
		return nil
	default:
		return errors.New("unsupported YAML node")
	}
}

// checkMapping rejects ambiguous JSON keys, including keys introduced through
// alias resolution. A merge entry still follows the shared YAML merge rules.
func (r *yamlBudget) checkMapping(node *yaml.Node, depth int) error {
	keys := make(map[string]bool)
	for index := 0; index < len(node.Content); index += 2 {
		key, value := node.Content[index], node.Content[index+1]
		if err := r.check(key, depth); err != nil {
			return err
		}
		resolved := resolveYAMLAlias(key)
		if resolved.Kind != yaml.ScalarNode {
			return errors.New("expected a scalar YAML mapping key")
		}
		if keys[resolved.Value] {
			return errors.New("duplicate YAML mapping key")
		}
		keys[resolved.Value] = true
		if err := r.check(value, depth); err != nil {
			return err
		}
	}
	return nil
}

// checkScalar charges one expanded scalar and keeps its JSON representation.
// Plain dates are strings in JSON. The YAML resolver can also infer a string
// for a valid JSON number outside machine precision, so recover that token.
func (r *yamlBudget) checkScalar(node *yaml.Node) error {
	if len(node.Value) > r.remainingScalarBytes {
		return ErrJSONDecodeLimit
	}
	r.remainingScalarBytes -= len(node.Value)
	tag := node.ShortTag()
	if tag == "!!timestamp" && node.Style&yaml.TaggedStyle == 0 {
		node.Tag = "!!str"
		return nil
	}
	if jsonNumberText.MatchString(node.Value) && (tag == "!!int" || tag == "!!float" || (tag == "!!str" && node.Style == 0)) {
		if tag == "!!int" && strings.ContainsAny(node.Value, ".eE") {
			return errors.New("expected an integer for YAML integer tag")
		}
		if !JSONNumberWithinLimit(json.Number(node.Value)) {
			return ErrJSONDecodeLimit
		}
		if tag == "!!str" {
			node.Tag = "!!float"
		}
		return nil
	}
	switch tag {
	case "!!str":
		return nil
	case "!!merge":
		if node.Value != "<<" {
			return errors.New("invalid YAML merge key")
		}
		return nil
	case "!!int", "!!float", "!!bool", "!!null":
		if node.Style&yaml.TaggedStyle != 0 {
			// Mapping keys also need tag validation even though conversion
			// ultimately uses their original text.
			var scalar any
			return node.Decode(&scalar)
		}
		return nil
	default:
		return errors.New("unsupported YAML scalar tag")
	}
}
