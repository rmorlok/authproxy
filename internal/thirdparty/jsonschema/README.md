# Tool JSON Schema engine

The Tool schema compiler and invocation validator use this private copy of
`github.com/santhosh-tekuri/jsonschema/v5`. AuthProxy keeps the engine source
here so it can add work limits and cancellation inside reference resolution,
metaschema validation, and recursive evaluation. The general schema compiler
and apply manifest validation use the upstream module from `go.mod`.

The production Go files and [Apache License 2.0](LICENSE) come from
[jsonschema v5.3.1](https://github.com/santhosh-tekuri/jsonschema/tree/16bce71af51f6a4a775f11e649a347a8803940d3).
Keep the pinned commit as the comparison point and mark modified upstream
files. The server and demo seed images include the license at
`/usr/share/doc/authproxy/jsonschema-LICENSE`.

## Work limits

Callers can choose step and recursion limits per operation. For example, after
registering a contact schema with `compiler.AddResource`, compile it and
validate one set of arguments with these calls.

```go
schema, err := compiler.CompileWithLimits(ctx, schemaURL, jsonschema.WorkLimits{
    MaxSteps: 100_000, MaxDepth: 64,
})
if err != nil {
    return err
}
return schema.ValidateWithLimits(ctx, arguments, jsonschema.WorkLimits{
    MaxSteps: 10_000, MaxDepth: 64,
})
```

Compilation uses a fresh copy of the compiler's resource state for each
bounded call. It charges reference resolution and native metaschema validation
to the same allowance. `AddResource` reads and parses the supplied source, so
callers can cap document size before registering it.

`errors.Is(err, jsonschema.ErrWorkLimit)` identifies exhausted steps or depth.
Context cancellation and deadlines also terminate the operation and return
their context error. The engine charges its own work. Callers supply resource
loading policy and manage time and I/O within any custom keyword, format, or
loader callbacks they register. `Compile` and `Validate` use the original
entry points for callers that choose their own policies.
