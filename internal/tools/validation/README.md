# Tool argument and output validation

This package checks caller arguments and successful structured output against a
Tool's JSON schemas. Compile a `Program` for a definition revision and reuse it
for that revision's invocations. It uses the same JSON Schema 2020-12 compiler
as Tool authoring, including local references and the ban on loading schemas
from the network or filesystem.

Schema compilation and runtime data validation share a fixed limit for JSON
numbers. Mantissa digits plus the absolute decimal exponent must total at most
4096. For example, `12e-3` consumes five digits. The check runs before the native
compiler or validator receives the numbers, and accepted values keep their
exact spelling and precision.

For example, a contact lookup can require an integer ID and return a name:

```go
program, err := validation.CompileWithContext(ctx,
    common.RawJSON(`{
        "type": "object",
        "required": ["id"],
        "properties": {"id": {"type": "integer"}},
        "additionalProperties": false
    }`),
    common.RawJSON(`{
        "type": "object",
        "required": ["name"],
        "properties": {"name": {"type": "string"}}
    }`),
    validation.Limits{
        MaxInputBytes: 64 * 1024,
        MaxOutputBytes: 1024 * 1024,
        MaxDepth: 32,
        MaxValues: 10000,
    },
)
if err != nil {
    return err
}

params, err := program.ValidateInput(ctx, common.RawJSON(`{"id":9007199254740993}`))
if err != nil {
    return err
}
// params["id"] is json.Number("9007199254740993"). Pass params to
// render.NewContext before preparing and sending the connection request.

// After execution, check only successful structuredContent.
err = program.ValidateOutput(ctx, common.RawJSON(`{"name":"Ada"}`))
```

The imports are `internal/tools/validation`, `internal/schema/common`, and
`internal/tools/render` from this module. The limits above are examples; the
invocation layer supplies its effective execution policy.

## Values and ownership

Arguments must contain exactly one JSON object. `{"id":"42"}` fails the
example schema because a string is not an integer. Validation never converts
types, inserts schema defaults, or removes properties. Allowed extra properties
remain in the returned map. JSON numbers keep their exact spelling and precision.

Each successful input check returns a new map and nested values. The compiled
program does not retain it or the supplied JSON bytes. Callers may change their
schema bytes after compilation and may reuse a program concurrently. Do not
modify an argument or output buffer while a validation call is reading it.
Malformed JSON, invalid UTF-8 bytes, trailing values, and duplicate object keys
are rejected. Escaped Unicode strings use Go's `encoding/json` decoding rules.

Output checking applies to `ToolResult.StructuredContent`, not text/image/audio
blocks or the whole result envelope. Call it only for successful results. A
missing output schema disables this check. A configured schema requires present
JSON: `nil` is missing, while `null` is a value. Thus schema `true` accepts
explicit `null` but rejects missing content; schema `false` rejects every value.
Validation leaves the original output bytes unchanged.

## Limits and errors

Data limits must be positive. Input and output have separate encoded byte caps,
including whitespace. Data depth counts nested objects and arrays, starting at
one for a root container. The value allowance counts containers and scalar
values. Object keys consume bytes.

`CompileWithContext` uses up to 64 million native schema work steps and 512
nested calls per schema. `Compile` applies the same limits with a background
context. Input and output evaluation each get a fresh allowance of 16 million
steps and 512 nested calls by default. `Limits.EvaluationWork` uses these
defaults when both fields are zero. An explicit override must provide positive
step and depth limits. The engine counts work across references, alternatives,
and collections. Its recursion depth is independent of decoded data depth.

The compiler and evaluator run synchronously and check cancellation at work
checkpoints. During invocation, preparation and both validation calls share the
invocation deadline. Errors use fixed categories to keep parser and evaluation
diagnostics private.

- `ErrInvalidInput` and `ErrInvalidOutput` identify invalid JSON or schema mismatches.
- `ErrLimit` identifies a decoded-data bound.
- `ErrWorkLimit` identifies work, recursion, or numeric representation limits in the native engine.
- Context cancellation and deadlines retain their Go error categories.

Compilation errors describe trusted authored schemas for definition handling.

The caller owns authorization, revision selection/caching, request execution,
and result formation. Input validation failures stop execution before dispatch.
Output validation failures may follow an upstream side effect. The executor
preserves send evidence and leaves retry decisions to the caller. Public Tool
invocation is tracked as a separate API change.

Run `go test -race ./internal/tools/validation ./internal/schema/resources/tools`
for validation and native compiler coverage.
