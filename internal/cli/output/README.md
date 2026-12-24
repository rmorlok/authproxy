# CLI output projections

`NewProjection` compiles a Go template or Kubernetes JSONPath expression.
Compile the expression before sending the API request so syntax and template
file errors surface before the command changes anything. Render the sanitized
response after the request succeeds.

```go
project, err := output.NewProjection("describe", "jsonpath={.name}", "", false)
if err != nil {
    return err
}
return project(stdout, map[string]any{"name": "calendar"})
```

This writes `calendar`. `jsonpath-as-json` writes a JSON array of selected
values. The `go-template-file` and `jsonpath-file` formats load the expression
from the supplied path. Missing-key handling follows the selected formatter
and `allowMissing` setting.

Pass a JSON-shaped value containing only fields the command can expose. The
formatter uses the supplied scalar types and buffers the rendered text before
writing it. For example, `ap` keeps its existing JSON conversion before passing
values to the projection. For plain JSON, YAML, or name output, the constructor
returns a nil projection and the caller supplies its usual formatter.
