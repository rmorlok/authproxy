package main

import (
	"encoding/json"
	"io"

	clioutput "github.com/rmorlok/authproxy/internal/cli/output"
)

// newApplyPrinter compiles an output expression before a mutation. The ap
// adapter keeps its existing JSON normalization, including float64 numbers
// used by current Go templates. Callers provide sanitized values.
func newApplyPrinter(format, expression string, allowMissing bool) (clioutput.Projection, error) {
	project, err := clioutput.NewProjection("apply", format, expression, allowMissing)
	if err != nil || project == nil {
		return project, err
	}

	return func(w io.Writer, value any) error {
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}

		var object any
		if err := json.Unmarshal(data, &object); err != nil {
			return err
		}
		return project(w, object)
	}, nil
}
