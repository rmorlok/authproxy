# Tool JSON Schema engine

The Tool schema compiler and invocation validator use this private copy of
`github.com/santhosh-tekuri/jsonschema/v5`. AuthProxy keeps the engine source
here so it can add work limits and cancellation inside reference resolution,
metaschema validation, and recursive evaluation. The general schema compiler
and apply manifest validation use the upstream module from `go.mod`.

The production Go files and [Apache License 2.0](LICENSE) come from
[jsonschema v5.3.1](https://github.com/santhosh-tekuri/jsonschema/tree/16bce71af51f6a4a775f11e649a347a8803940d3).
The local change in `schema.go` passes enum error messages as literal text to
the formatter. Keep the pinned commit as the comparison point and mark modified
upstream files. The server and demo seed images include the license at
`/usr/share/doc/authproxy/jsonschema-LICENSE`.
