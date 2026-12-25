package openapisource

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestVisitSchemaChildren checks the relative locations across each container
// form, including escaped property names and opaque annotation values.
func TestVisitSchemaChildren(t *testing.T) {
	annotatedValue := map[string]any{"properties": map[string]any{"annotation-only": false}}
	schema := map[string]any{
		"$defs":            map[string]any{"a/b~": true},
		"definitions":      map[string]any{"fallback": false},
		"dependentSchemas": map[string]any{"next": true},
		"properties":       map[string]any{"": false},
		"prefixItems":      []any{false, true},
		"items":            false,
		"contentSchema":    true,
		"default":          annotatedValue,
		"examples":         []any{annotatedValue},
		"x-example":        annotatedValue,
	}

	// Collect immediate schema positions. Booleans are schemas, including false.
	children := make(map[string]any)
	err := visitSchemaChildren(schema, func(path string, value any) error {
		children[path] = value
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"/$defs/a~1b~0":          true,
		"/definitions/fallback":  false,
		"/dependentSchemas/next": true,
		"/properties/":           false,
		"/prefixItems/0":         false,
		"/prefixItems/1":         true,
		"/items":                 false,
		"/contentSchema":         true,
	}, children)
}

// TestVisitSchemaChildrenRejectsMalformedPositions checks that a keyword does
// not claim a schema location when its container or child is the wrong type.
func TestVisitSchemaChildrenRejectsMalformedPositions(t *testing.T) {
	for _, fixture := range []struct {
		keyword string
		value   any
	}{
		{"$defs", []any{true}},
		{"properties", map[string]any{"bad": nil}},
		{"oneOf", map[string]any{"bad": false}},
		{"allOf", []any{"bad"}},
		{"items", []any{true}},
	} {
		t.Run(fixture.keyword, func(t *testing.T) {
			// None of these values may reach the schema callback.
			err := visitSchemaChildren(map[string]any{fixture.keyword: fixture.value}, func(string, any) error {
				t.Fatal("unexpected schema child")
				return nil
			})
			require.ErrorIs(t, err, ErrInvalidSchemaLocation)
		})
	}
}

// TestVisitSchemaChildrenStopsOnCallbackError ensures that the caller can
// stop traversal after one child, for example when its budget runs out.
func TestVisitSchemaChildrenStopsOnCallbackError(t *testing.T) {
	stop := errors.New("stop traversal")
	var visited []string
	// Return a caller error on the first child of a two-element array.
	err := visitSchemaChildren(map[string]any{"anyOf": []any{true, false}}, func(path string, _ any) error {
		visited = append(visited, path)
		return stop
	})
	require.ErrorIs(t, err, stop)
	require.Equal(t, []string{"/anyOf/0"}, visited)
}
