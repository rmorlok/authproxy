package main

import (
	"io"

	clioutput "github.com/rmorlok/authproxy/internal/cli/output"
	"github.com/spf13/cobra"
)

// discoveryOutputOptions holds the output flags for a single discovery command.
// The expression can be a literal or a path, depending on the format.
type discoveryOutputOptions struct {
	format       string
	expression   string
	allowMissing bool
}

// register adds the discovery output controls, defaulting to a full JSON result.
func (o *discoveryOutputOptions) register(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&o.format, "output", "o", "json", "Output format (json, yaml, go-template[-file], jsonpath[-file], jsonpath-as-json)")
	cmd.Flags().StringVar(&o.expression, "template", "", "Go-template or JSONPath expression, or path with a file output format")
	cmd.Flags().BoolVar(&o.allowMissing, "allow-missing-template-keys", true, "Ignore missing fields in templates and JSONPath")
}

// prepare validates the flags and compiles any projection before the command
// loads credentials. The returned printer receives a validated discovery DTO.
func (o discoveryOutputOptions) prepare() (func(io.Writer, any) error, error) {
	return clioutput.NewResultPrinter(
		"discovery", // name
		o.format,
		o.expression,
		o.allowMissing,
	)
}
