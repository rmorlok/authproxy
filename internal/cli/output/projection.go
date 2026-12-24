// Package output provides parsers and renderers for CLI output projections.
package output

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"text/template"

	"k8s.io/client-go/util/jsonpath"
)

// Projection writes a Go-template or JSONPath selection from a JSON-shaped
// value. The caller prepares the value and removes fields that must stay
// private. Compile a separate projection for each render because JSONPath
// execution can update its parsed state.
type Projection func(io.Writer, any) error

// NewProjection compiles an output expression before the command performs any
// requests. The name identifies the template. Plain output formats return a
// nil projection so callers can keep their normal JSON, YAML, or name output.
// A render error leaves the destination untouched.
func NewProjection(name, format, expression string, allowMissing bool) (Projection, error) {
	if before, after, ok := strings.Cut(format, "="); ok {
		if expression != "" {
			return nil, fmt.Errorf("supply the template only once")
		}
		format, expression = before, after
	}

	switch format {
	case "", "name", "json", "yaml":
		if expression != "" {
			return nil, fmt.Errorf("--template requires a template or JSONPath output format")
		}
		return nil, nil
	case "go-template",
		"go-template-file",
		"jsonpath",
		"jsonpath-file",
		"jsonpath-as-json":
	default:
		return nil, fmt.Errorf("unsupported output format %q", format)
	}

	if expression == "" {
		return nil, fmt.Errorf("a template expression or file is required")
	}

	if strings.HasSuffix(format, "-file") {
		data, err := os.ReadFile(expression)
		if err != nil {
			return nil, fmt.Errorf("cannot read template file: %w", err)
		}
		expression = string(data)
	}

	var execute func(io.Writer, any) error
	if strings.HasPrefix(format, "go-template") {
		option := "missingkey=error"
		if allowMissing {
			option = "missingkey=default"
		}

		t, err := template.
			New(name).
			Option(option).
			Parse(expression)
		if err != nil {
			return nil, fmt.Errorf("invalid Go template: %w", err)
		}

		execute = t.Execute
	} else {
		p := jsonpath.
			New(name).
			AllowMissingKeys(allowMissing)
		p.EnableJSONOutput(format == "jsonpath-as-json")

		if err := p.Parse(expression); err != nil {
			return nil, fmt.Errorf("invalid JSONPath: %w", err)
		}

		execute = p.Execute
	}

	return func(w io.Writer, value any) error {
		// A template can fail after producing some text. Commit its result to
		// the caller's writer only once the entire render succeeds.
		var out bytes.Buffer
		if err := execute(&out, value); err != nil {
			return fmt.Errorf("cannot render output: %w", err)
		}

		_, err := out.WriteTo(w)
		return err
	}, nil
}
