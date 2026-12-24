package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/thirdparty/jsonschema"
)

const (
	nativeSchemaDialect = "https://json-schema.org/draft/2020-12/schema"
	maxSchemaBytes      = 256 * 1024
	maxSchemaDepth      = 64
	schemaResourceURL   = "https://authproxy.invalid/tool-schema.json"

	// Native compilation has a separate allowance per schema because shallow
	// source can still require many resource lookups or nested reference calls.
	maxSchemaCompileSteps = 64_000_000
	maxSchemaCompileDepth = 512
)

// CompileInputSchema compiles a required native JSON Schema 2020-12 document
// with an explicitly declared object root. References must resolve within the
// document; compilation never loads external resources. The returned validator
// owns its parsed source and may be reused concurrently if it is not mutated.
// Validation checks values without applying defaults, coercing types, or removing
// properties. Callers should decode JSON numbers with json.Decoder.UseNumber.
func CompileInputSchema(raw common.RawJSON) (*jsonschema.Schema, error) {
	return CompileInputSchemaWithContext(context.Background(), raw)
}

// CompileInputSchemaWithContext applies the input schema contract and observes
// caller cancellation before parsing and during bounded native compilation.
func CompileInputSchemaWithContext(ctx context.Context, raw common.RawJSON) (*jsonschema.Schema, error) {
	return compileSchema(ctx, raw, true)
}

// CompileOutputSchema compiles a required native JSON Schema 2020-12 document
// that may accept any JSON value, including a boolean schema. An omitted output
// schema must be handled by the caller. Source ownership, local-reference policy,
// concurrent reuse, and read-only validation match CompileInputSchema.
func CompileOutputSchema(raw common.RawJSON) (*jsonschema.Schema, error) {
	return CompileOutputSchemaWithContext(context.Background(), raw)
}

// CompileOutputSchemaWithContext applies the output schema contract and observes
// caller cancellation before parsing and during bounded native compilation.
func CompileOutputSchemaWithContext(ctx context.Context, raw common.RawJSON) (*jsonschema.Schema, error) {
	return compileSchema(ctx, raw, false)
}

// validateSchema attaches the resource field's validation path to schema
// compilation errors without validating or changing invocation data.
func validateSchema(
	raw common.RawJSON,
	requireObject bool,
	vc *common.ValidationContext,
) error {
	if _, err := compileSchema(vc.Context(), raw, requireObject); err != nil {
		return vc.NewError(err.Error())
	}
	return nil
}

// compileSchema applies the shared native-schema policy before retaining the
// compiled validator. Input roots explicitly declare object; a local root $ref
// may accompany that declaration. Source numbers must fit the rational
// expansion bound before the native compiler runs its metaschema checks.
func compileSchema(ctx context.Context, raw common.RawJSON, requireObject bool) (*jsonschema.Schema, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	document, err := parseSchemaDocument(raw)
	if err != nil {
		return nil, err
	}
	if !schemaJSONNumbersAllowed(document) {
		return nil, fmt.Errorf("JSON schema number exceeds %d digits (mantissa digits plus absolute exponent)", common.MaxJSONSchemaNumberDigits)
	}

	switch root := document.(type) {
	case map[string]any:
		if requireObject && !hasExplicitObjectType(root["type"]) {
			return nil, fmt.Errorf("input schema must declare top-level type object or [object]")
		}

		// Check the root before compilation: Compiler.Draft is a default, not
		// a restriction on an explicitly declared older dialect.
		if err := validateNativeSchemaDialect(root); err != nil {
			return nil, err
		}
	case bool:
		if requireObject {
			return nil, fmt.Errorf("input schema must declare top-level type object or [object]")
		}
	}

	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft2020
	compiler.LoadURL = func(string) (io.ReadCloser, error) {
		return nil, fmt.Errorf("external JSON schema loading is disabled; bundle references in the schema")
	}

	compiler.RegisterExtension(
		"authproxy-native-dialect",
		nil, // meta
		nativeSchemaDialectCompiler{},
	)

	// The engine also parses the size-bounded source when registering it. Skip
	// that work if structural validation spent the caller's remaining time.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := compiler.AddResource(
		schemaResourceURL,
		bytes.NewReader(raw),
	); err != nil {
		return nil, fmt.Errorf("invalid JSON schema: %w", err)
	}

	schema, err := compiler.CompileWithLimits(
		ctx,
		schemaResourceURL,
		jsonschema.WorkLimits{
			MaxSteps: maxSchemaCompileSteps,
			MaxDepth: maxSchemaCompileDepth,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("invalid JSON schema: %w", err)
	}

	return schema, nil
}

// parseSchemaDocument owns a number-preserving JSON Schema object or boolean.
// It applies the shared source size and depth limits without compiling the
// document or interpreting validation keywords.
func parseSchemaDocument(raw common.RawJSON) (any, error) {
	if len(raw) > maxSchemaBytes {
		return nil, fmt.Errorf("JSON schema exceeds %d bytes", maxSchemaBytes)
	}

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()

	var document any
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("invalid JSON schema: %v", err)
	}

	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("JSON schema must contain exactly one JSON value")
	}

	if !schemaJSONDepthAllowed(document, maxSchemaDepth) {
		return nil, fmt.Errorf("JSON schema nesting exceeds %d levels", maxSchemaDepth)
	}

	switch document.(type) {
	case map[string]any, bool:
		return document, nil
	default:
		return nil, fmt.Errorf("JSON schema must be an object or boolean")
	}
}

// hasExplicitObjectType avoids trying to infer the root type through arbitrary
// compositions, references, or conditionals. A singleton type array is the
// equivalent JSON Schema spelling of type: object.
func hasExplicitObjectType(value any) bool {
	if value == "object" {
		return true
	}

	types, ok := value.([]any)
	return ok && len(types) == 1 && types[0] == "object"
}

// schemaJSONDepthAllowed bounds all authored JSON, including annotation data,
// without interpreting objects inside examples/default/const as schemas.
func schemaJSONDepthAllowed(value any, remaining int) bool {
	switch value := value.(type) {
	case map[string]any:
		if remaining == 0 {
			return false
		}
		for _, child := range value {
			if !schemaJSONDepthAllowed(child, remaining-1) {
				return false
			}
		}
	case []any:
		if remaining == 0 {
			return false
		}
		for _, child := range value {
			if !schemaJSONDepthAllowed(child, remaining-1) {
				return false
			}
		}
	}
	return true
}

// schemaJSONNumbersAllowed checks the entire depth-bounded document. Numbers
// can occur in nested constants and enumerations, and local references can
// make arbitrary document locations part of the compiled schema.
func schemaJSONNumbersAllowed(value any) bool {
	switch value := value.(type) {
	case json.Number:
		return common.JSONNumberWithinLimit(value)
	case map[string]any:
		for _, child := range value {
			if !schemaJSONNumbersAllowed(child) {
				return false
			}
		}
	case []any:
		for _, child := range value {
			if !schemaJSONNumbersAllowed(child) {
				return false
			}
		}
	}
	return true
}

// nativeSchemaDialectCompiler applies policy at the library's actual schema
// boundaries, including local references to nonstandard locations. Annotation
// values that merely contain $schema or $ref remain ordinary data. The library
// does not compile unused definitions; their dialect declarations are checked
// if a reference makes them part of the compiled schema.
type nativeSchemaDialectCompiler struct{}

// Compile checks the dialect at one compiler-selected schema location without
// adding runtime validation or interpreting annotation data.
func (nativeSchemaDialectCompiler) Compile(
	_ jsonschema.CompilerContext,
	schema map[string]any,
) (jsonschema.ExtSchema, error) {
	return nil, validateNativeSchemaDialect(schema)
}

// validateNativeSchemaDialect accepts an omitted declaration or the explicit
// native dialect, including its equivalent empty-fragment URI spelling.
func validateNativeSchemaDialect(schema map[string]any) error {
	if declaration, present := schema["$schema"]; present {
		dialect, ok := declaration.(string)
		if !ok || strings.TrimSuffix(dialect, "#") != nativeSchemaDialect {
			return fmt.Errorf("only JSON Schema 2020-12 is supported")
		}
	}
	return nil
}
