package jsonschema_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/thirdparty/jsonschema"
	"github.com/stretchr/testify/require"
)

const limitTestSchemaURL = "https://example.test/limits.json"

var ampleWork = jsonschema.WorkLimits{MaxSteps: 100_000, MaxDepth: 128}

// TestValidateWithLimitsNumberExpansion charges an exponent before converting
// the number to an exact rational for comparison.
func TestValidateWithLimitsNumberExpansion(t *testing.T) {
	schema, err := jsonschema.CompileString(limitTestSchemaURL, `{"minimum":1}`)
	require.NoError(t, err)
	number := json.Number("1e2000")
	require.NoError(t, schema.ValidateWithLimits(t.Context(), number, ampleWork))
	require.ErrorIs(t, schema.ValidateWithLimits(t.Context(), number,
		jsonschema.WorkLimits{MaxSteps: 100, MaxDepth: 128}), jsonschema.ErrWorkLimit)
}

// TestValidateWithLimitsRecursiveSchema verifies that recursive local
// references preserve validation semantics, with independent step and depth
// limits for each invocation.
func TestValidateWithLimitsRecursiveSchema(t *testing.T) {
	const source = `{
		"$ref": "#/$defs/node",
		"$defs": {
			"node": {
				"anyOf": [
					{"type": "null"},
					{"type": "object", "required": ["next"], "properties": {"next": {"$ref": "#/$defs/node"}}}
				]
			}
		}
	}`
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource(limitTestSchemaURL, strings.NewReader(source)))
	schema, err := compiler.CompileWithLimits(t.Context(), limitTestSchemaURL, ampleWork)
	require.NoError(t, err)

	// A recursive chain ending in null satisfies the schema. A boolean leaf
	// still produces the native validation error under a generous limit.
	valid := map[string]any{"next": map[string]any{"next": nil}}
	invalid := map[string]any{"next": map[string]any{"next": true}}
	require.NoError(t, schema.ValidateWithLimits(t.Context(), valid, ampleWork))
	var limitedError, legacyError *jsonschema.ValidationError
	require.ErrorAs(t, schema.ValidateWithLimits(t.Context(), invalid, ampleWork), &limitedError)
	require.ErrorAs(t, schema.Validate(invalid), &legacyError)
	require.Equal(t, legacyError, limitedError)

	for _, tc := range []struct {
		name   string
		limits jsonschema.WorkLimits
	}{
		{"steps", jsonschema.WorkLimits{MaxSteps: 2, MaxDepth: 128}},
		{"depth", jsonschema.WorkLimits{MaxSteps: 100_000, MaxDepth: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, schema.ValidateWithLimits(t.Context(), valid, tc.limits), jsonschema.ErrWorkLimit)
		})
	}

	// The earlier aborts do not change the schema or subsequent allowances.
	require.NoError(t, schema.Validate(valid))
	require.NoError(t, schema.ValidateWithLimits(t.Context(), valid, ampleWork))
}

// TestValidateWithLimitsCombinatorAbort verifies that an interrupted child
// remains a terminal error even when the surrounding combinator can accept a
// mismatched branch.
func TestValidateWithLimitsCombinatorAbort(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		value        any
	}{
		{"not", `{"not":{"allOf":[false]}}`, "value"},
		{"anyOf", `{"anyOf":[{"allOf":[false]},true]}`, "value"},
		{"oneOf", `{"oneOf":[{"allOf":[false]},true]}`, "value"},
		{"if", `{"if":{"allOf":[false]},"then":false}`, "value"},
		{"contains", `{"contains":{"allOf":[false]},"minContains":0}`, []any{"value"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema, err := jsonschema.CompileString(limitTestSchemaURL, tc.source)
			require.NoError(t, err)
			require.NoError(t, schema.Validate(tc.value))

			// Enter the combinator and its first branch. The nested schema
			// exceeds the depth allowance before its ordinary mismatch.
			limits := jsonschema.WorkLimits{MaxSteps: ampleWork.MaxSteps, MaxDepth: 2}
			require.ErrorIs(t, schema.ValidateWithLimits(t.Context(), tc.value, limits), jsonschema.ErrWorkLimit)
		})
	}
}

// TestValidateWithLimitsCollectionWork checks that collection comparisons
// spend the allowance even without visiting recursive subschemas.
func TestValidateWithLimitsCollectionWork(t *testing.T) {
	plain, err := jsonschema.CompileString(limitTestSchemaURL, `{"type":"array"}`)
	require.NoError(t, err)
	schema, err := jsonschema.CompileString(limitTestSchemaURL, `{"type":"array","uniqueItems":true}`)
	require.NoError(t, err)
	items := []any{1, 2, 3, 4, 5}
	limits := jsonschema.WorkLimits{MaxSteps: 10, MaxDepth: 128}

	// There is enough work for the base array visit. Comparing the distinct
	// items for uniqueness requires additional work.
	require.NoError(t, plain.ValidateWithLimits(t.Context(), items, limits))
	require.NoError(t, schema.ValidateWithLimits(t.Context(), items, ampleWork))
	require.ErrorIs(t, schema.ValidateWithLimits(t.Context(), items, limits), jsonschema.ErrWorkLimit)
}

// TestValidateWithLimitsCancellation exercises both an expired deadline at
// entry and cancellation while a validation branch is running.
func TestValidateWithLimitsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	called := false
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat = true
	compiler.Formats["cancel-validation"] = func(any) bool {
		called = true
		cancel()
		return true
	}
	// The custom format cancels during the first nested check, before allOf
	// proceeds to the integer check. The surrounding not cannot consume it.
	require.NoError(t, compiler.AddResource(limitTestSchemaURL, strings.NewReader(
		`{"not":{"allOf":[{"format":"cancel-validation"},{"type":"integer"}]}}`,
	)))
	schema, err := compiler.Compile(limitTestSchemaURL)
	require.NoError(t, err)
	require.ErrorIs(t, schema.ValidateWithLimits(ctx, "value", ampleWork), context.Canceled)
	require.True(t, called)

	past, stop := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer stop()
	called = false
	require.ErrorIs(t, schema.ValidateWithLimits(past, "value", ampleWork), context.DeadlineExceeded)
	require.False(t, called)
}

// TestValidateWithLimitsConcurrent uses one compiled schema with independent
// limits and contexts. The legacy entry point may use it concurrently too.
func TestValidateWithLimitsConcurrent(t *testing.T) {
	schema, err := jsonschema.CompileString(limitTestSchemaURL, `{"type":"array","items":{"type":"integer"}}`)
	require.NoError(t, err)
	items := []any{1, 2, 3}
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"limited", func(t *testing.T) {
			require.ErrorIs(t, schema.ValidateWithLimits(t.Context(), items,
				jsonschema.WorkLimits{MaxSteps: 2, MaxDepth: 128}), jsonschema.ErrWorkLimit)
		}},
		{"canceled", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, schema.ValidateWithLimits(ctx, items, ampleWork), context.Canceled)
		}},
		{"allowed", func(t *testing.T) {
			require.NoError(t, schema.ValidateWithLimits(t.Context(), items, ampleWork))
		}},
		{"legacy", func(t *testing.T) {
			require.NoError(t, schema.Validate(items))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t)
		})
	}
}

// cancelCompileOnMarker cancels a test compilation after it reaches an
// explicitly marked subschema. It installs no runtime validator.
type cancelCompileOnMarker struct {
	cancel context.CancelFunc
	called *bool
}

// Compile observes a marker after native compilation has entered the branch.
func (e cancelCompileOnMarker) Compile(_ jsonschema.CompilerContext, source map[string]any) (jsonschema.ExtSchema, error) {
	if source["testCancel"] == true {
		*e.called = true
		e.cancel()
	}
	return nil, nil
}

// TestCompileWithLimitsBudgetsBuiltInMetaschema verifies that a flat authored
// schema still spends recursion depth in the built-in metaschema.
func TestCompileWithLimitsBudgetsBuiltInMetaschema(t *testing.T) {
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource(limitTestSchemaURL, strings.NewReader(`{"type":"integer"}`)))

	// The authored root has no reference or nested schemas. Validation of its
	// keywords against the built-in metaschema still traverses a schema graph.
	schema, err := compiler.CompileWithLimits(t.Context(), limitTestSchemaURL,
		jsonschema.WorkLimits{MaxSteps: ampleWork.MaxSteps, MaxDepth: 3})
	require.ErrorIs(t, err, jsonschema.ErrWorkLimit)
	require.Nil(t, schema)

	schema, err = compiler.CompileWithLimits(t.Context(), limitTestSchemaURL, ampleWork)
	require.NoError(t, err)
	require.NoError(t, schema.Validate(12))
}

// TestCompileWithLimitsIgnoresLegacyResourceCache ensures an unmetered prior
// compile cannot skip reference loading in an opt-in operation.
func TestCompileWithLimitsIgnoresLegacyResourceCache(t *testing.T) {
	const external = "https://example.test/external.json"
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource(limitTestSchemaURL, strings.NewReader(`{"$ref":"`+external+`"}`)))
	compiler.LoadURL = func(url string) (io.ReadCloser, error) {
		require.Equal(t, external, url)
		return io.NopCloser(strings.NewReader(`{"type":"integer"}`)), nil
	}
	legacy, err := compiler.Compile(limitTestSchemaURL)
	require.NoError(t, err)
	require.NoError(t, legacy.Validate(12))

	// The limited compile must use the current loader policy and report its
	// failure. The already compiled legacy schema remains usable.
	blocked := errors.New("load blocked by test policy")
	compiler.LoadURL = func(string) (io.ReadCloser, error) { return nil, blocked }
	schema, err := compiler.CompileWithLimits(t.Context(), limitTestSchemaURL, ampleWork)
	require.ErrorIs(t, err, blocked)
	require.Nil(t, schema)
	require.NoError(t, legacy.Validate(12))
}

// TestCompileWithLimitsReusesCompilerAfterAbort checks work-limit and mid-run
// cancellation errors. Neither may leave a partially compiled schema cached.
func TestCompileWithLimitsReusesCompilerAfterAbort(t *testing.T) {
	const source = `{"allOf":[
		{"testCancel":true,"type":"object"},
		{"required":["value"],"properties":{"value":{"type":"integer"}}}
	]}`
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource(limitTestSchemaURL, strings.NewReader(source)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	called := false
	compiler.RegisterExtension("cancel-on-marker", nil, cancelCompileOnMarker{cancel: cancel, called: &called})

	// A small allowance aborts before reaching the authored extension.
	schema, err := compiler.CompileWithLimits(ctx, limitTestSchemaURL,
		jsonschema.WorkLimits{MaxSteps: 1, MaxDepth: 128})
	require.ErrorIs(t, err, jsonschema.ErrWorkLimit)
	require.Nil(t, schema)
	require.False(t, called)

	// A larger allowance reaches the marker and is canceled before the next
	// branch can compile. The canceled operation must return no schema.
	schema, err = compiler.CompileWithLimits(ctx, limitTestSchemaURL, ampleWork)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, schema)
	require.True(t, called)

	// A fresh context on the same compiler must still compile the required
	// field and its type. The marker's cancellation belongs to the old context.
	schema, err = compiler.CompileWithLimits(t.Context(), limitTestSchemaURL, ampleWork)
	require.NoError(t, err)
	require.NoError(t, schema.Validate(map[string]any{"value": 1}))
	var invalid *jsonschema.ValidationError
	require.ErrorAs(t, schema.Validate(map[string]any{}), &invalid)
	require.ErrorAs(t, schema.Validate(map[string]any{"value": "1"}), &invalid)
}
