package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	clioutput "github.com/rmorlok/authproxy/internal/cli/output"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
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
	format, _, _ := strings.Cut(o.format, "=")
	if format == "" || format == "name" {
		return nil, fmt.Errorf("unsupported output format %q", format)
	}
	project, err := clioutput.NewProjection("ap-agent", o.format, o.expression, o.allowMissing)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return func(w io.Writer, result any) error {
			return writeDiscoveryResult(w, result, format)
		}, nil
	}
	return func(w io.Writer, result any) error {
		// Use the published JSON field names and omit fields outside the DTO.
		encoded, err := json.Marshal(result)
		if err != nil {
			return errors.New("cannot encode discovery result")
		}
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		var object any
		if err := decoder.Decode(&object); err != nil {
			return errors.New("cannot encode discovery result")
		}
		if err := project(w, discoveryProjectionNumbers(object)); err != nil {
			// Render errors can quote data from the API response.
			return errors.New("cannot render discovery projection")
		}
		return nil
	}, nil
}

// writeDiscoveryResult encodes the typed response as JSON or YAML. Marshaling
// the DTO directly preserves the structure and precision of raw JSON values.
func writeDiscoveryResult(w io.Writer, result any, format string) error {
	var encoded []byte
	var err error
	if format == "yaml" {
		encoded, err = yaml.Marshal(result)
	} else {
		encoded, err = json.MarshalIndent(result, "", "  ")
		encoded = append(encoded, '\n')
	}
	if err != nil {
		return errors.New("cannot encode discovery result")
	}
	n, err := w.Write(encoded)
	if err != nil {
		return errors.New("cannot write discovery result")
	}
	if n != len(encoded) {
		return io.ErrShortWrite
	}
	return nil
}

// discoveryProjectionNumbers converts exact native integers in place so the
// template engines can compare them numerically. Other numbers keep their
// json.Number representation, which preserves their original text on output.
func discoveryProjectionNumbers(value any) any {
	switch value := value.(type) {
	case map[string]any:
		for key, field := range value {
			value[key] = discoveryProjectionNumbers(field)
		}
	case []any:
		for index, item := range value {
			value[index] = discoveryProjectionNumbers(item)
		}
	case json.Number:
		if value == "-0" {
			return value
		}
		if n, err := value.Int64(); err == nil {
			return n
		}
		if n, err := strconv.ParseUint(value.String(), 10, 64); err == nil {
			return n
		}
	}
	return value
}
