// Package validation checks Tool arguments and successful structured output
// against the native schemas captured with a definition revision.
package validation

import (
	"context"
	"errors"
	"fmt"

	"github.com/rmorlok/authproxy/internal/schema/common"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/thirdparty/jsonschema"
)

var (
	// ErrInvalidInput means arguments are not one JSON object matching the input schema.
	ErrInvalidInput = errors.New("tool arguments do not match the input schema")
	// ErrInvalidOutput means required structured content is absent or does not match its schema.
	ErrInvalidOutput = errors.New("tool structured output does not match the output schema")
	// ErrLimit means JSON data exceeds a byte, nesting, value, or numeric expansion bound.
	ErrLimit = errors.New("tool schema validation data limit exceeded")
	// ErrWorkLimit means native schema compilation or evaluation exceeded its work limits.
	ErrWorkLimit = jsonschema.ErrWorkLimit
)

// Limits bounds decoded JSON data and native schema evaluation. Decoding also
// checks every number against common.MaxJSONSchemaNumberDigits.
type Limits struct {
	MaxInputBytes  int // Encoded argument bytes, including whitespace.
	MaxOutputBytes int // Encoded structured-content bytes, including whitespace.
	MaxDepth       int // Nested containers; a root object or array has depth one.
	MaxValues      int // JSON values, including containers; object keys are not values.
	// EvaluationWork applies separately to input and output. The zero value
	// selects the Tool defaults for native work and recursion.
	EvaluationWork jsonschema.WorkLimits
}

// Program owns a compiled input schema and an optional compiled output schema.
// Compile once per definition revision and reuse concurrently. No invocation
// values or caller-owned schema bytes are retained between calls.
type Program struct {
	input  *jsonschema.Schema // Required object-rooted argument contract.
	output *jsonschema.Schema // Nil only when the definition omits outputSchema.
	limits Limits             // Effective caller-supplied data limits, copied at compile time.
}

// Compile prepares a schema program under the Tool work limits. Call
// CompileWithContext to share a preparation or invocation deadline.
func Compile(inputSchema, outputSchema common.RawJSON, limits Limits) (*Program, error) {
	return CompileWithContext(context.Background(), inputSchema, outputSchema, limits)
}

// CompileWithContext applies the same schema policy as authored Tool definitions:
// JSON Schema 2020-12 with local references and finite native work. The context
// applies to both schemas. Empty outputSchema disables output validation.
// All supplied limits must be positive. Errors are intended for trusted callers.
func CompileWithContext(
	ctx context.Context,
	inputSchema, outputSchema common.RawJSON,
	limits Limits,
) (*Program, error) {
	if limits.MaxInputBytes <= 0 ||
		limits.MaxOutputBytes <= 0 ||
		limits.MaxDepth <= 0 ||
		limits.MaxValues <= 0 {
		return nil, errors.New("tool schema validation limits must all be positive")
	}

	if limits.EvaluationWork == (jsonschema.WorkLimits{}) {
		// Native checks may visit one decoded value several times. Engine
		// recursion also includes reference and composition frames.
		limits.EvaluationWork = jsonschema.WorkLimits{MaxSteps: 16_000_000, MaxDepth: 512}
	} else if limits.EvaluationWork.MaxSteps <= 0 || limits.EvaluationWork.MaxDepth <= 0 {
		return nil, errors.New("tool schema evaluation limits must all be positive")
	}

	input, err := toolschema.CompileInputSchemaWithContext(ctx, inputSchema)
	if err != nil {
		return nil, fmt.Errorf("input schema: %w", err)
	}

	var output *jsonschema.Schema
	if len(outputSchema) != 0 {
		output, err = toolschema.CompileOutputSchemaWithContext(ctx, outputSchema)
		if err != nil {
			return nil, fmt.Errorf("output schema: %w", err)
		}
	}

	return &Program{
		input:  input,
		output: output,
		limits: limits,
	}, nil
}

// ValidateInput decodes and validates one argument object, returning a private
// JSON tree suitable for render.Input.Params. Numbers remain json.Number; no
// defaults, coercion, or removal of unknown fields occurs. Failures return no
// partial tree and never expose argument values or library validation details.
// The caller must not modify raw during this call.
func (p *Program) ValidateInput(
	ctx context.Context,
	raw common.RawJSON,
) (map[string]any, error) {
	value, err := decode(ctx, raw, p.limits.MaxInputBytes, p.limits)
	if err != nil {
		return nil, validationError(err, ErrInvalidInput)
	}

	object, ok := value.(map[string]any)
	if !ok {
		return nil, ErrInvalidInput
	}

	if err := p.input.ValidateWithLimits(ctx, object, p.limits.EvaluationWork); err != nil {
		return nil, validationError(err, ErrInvalidInput)
	}

	return object, nil
}

// ValidateOutput checks successful structuredContent without changing its raw
// bytes. Callers must skip this method for Tool error results. Omitted schemas
// skip validation; any configured schema requires present JSON, so absent
// content differs from an explicit null even for the boolean schema true.
// Rich content blocks and the result envelope are checked by their producers.
func (p *Program) ValidateOutput(ctx context.Context, raw common.RawJSON) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.output == nil {
		return nil
	}

	value, err := decode(ctx, raw, p.limits.MaxOutputBytes, p.limits)
	if err != nil {
		return validationError(err, ErrInvalidOutput)
	}

	if err := p.output.ValidateWithLimits(ctx, value, p.limits.EvaluationWork); err != nil {
		return validationError(err, ErrInvalidOutput)
	}

	return nil
}

// validationError preserves cancellation and limit categories and replaces
// other decoder or evaluator diagnostics with a fixed error.
func validationError(err, invalid error) error {
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrLimit) ||
		errors.Is(err, ErrWorkLimit) {
		return err
	}
	
	return invalid
}
