package main

import (
	"io"

	clioutput "github.com/rmorlok/authproxy/internal/cli/output"
	"github.com/spf13/cobra"
)

// resultOutputOptions holds the output flags for a single command.
// The expression can be a literal or a path, depending on the format.
type resultOutputOptions struct {
	format       string
	expression   string
	allowMissing bool
}

// register adds the output controls, defaulting to a full JSON result.
func (o *resultOutputOptions) register(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&o.format, "output", "o", "json", "Output format (json, yaml, go-template[-file], jsonpath[-file], jsonpath-as-json)")
	cmd.Flags().StringVar(&o.expression, "template", "", "Go-template or JSONPath expression, or path with a file output format")
	cmd.Flags().BoolVar(&o.allowMissing, "allow-missing-template-keys", true, "Ignore missing fields in templates and JSONPath")
}

// prepare validates the flags and compiles any projection before the command
// loads credentials. The returned printer receives a validated public result.
func (o resultOutputOptions) prepare(name string) (func(io.Writer, any) error, error) {
	return clioutput.NewResultPrinter(
		name,
		o.format,
		o.expression,
		o.allowMissing,
	)
}
