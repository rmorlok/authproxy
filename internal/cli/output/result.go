package output

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// NewResultPrinter validates output flags and prepares a printer for public
// API result DTOs. The caller supplies a validated value that is safe to show
// to the user. The name identifies the result in diagnostics. Plain JSON and
// YAML preserve raw JSON values, including null and exact numeric spellings.
func NewResultPrinter(name, format, expression string, allowMissing bool) (Projection, error) {
	wireFormat, _, _ := strings.Cut(format, "=")
	if wireFormat == "" || wireFormat == "name" {
		return nil, fmt.Errorf("unsupported output format %q", wireFormat)
	}

	project, err := NewProjection(name, format, expression, allowMissing)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return func(w io.Writer, result any) error {
			return writeResult(w, result, wireFormat, name)
		}, nil
	}

	return func(w io.Writer, result any) error {
		// Use the published JSON field names and retain number precision in
		// structured content and schemas during projection.
		encoded, err := json.Marshal(result)
		if err != nil {
			return fmt.Errorf("cannot encode %s result", name)
		}

		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()

		var object any
		if err := decoder.Decode(&object); err != nil {
			return fmt.Errorf("cannot encode %s result", name)
		}

		if err := project(w, projectionNumbers(object)); err != nil {
			// Render errors can quote data from the API response.
			return fmt.Errorf("cannot render %s projection", name)
		}

		return nil
	}, nil
}

// writeResult encodes the typed result before writing any output. Marshaling
// the DTO directly preserves the structure and precision of raw JSON values.
func writeResult(w io.Writer, result any, format, name string) error {
	var encoded []byte
	var err error
	if format == "yaml" {
		encoded, err = yaml.Marshal(result)
	} else {
		encoded, err = json.MarshalIndent(result, "", "  ")
		encoded = append(encoded, '\n')
	}
	if err != nil {
		return fmt.Errorf("cannot encode %s result", name)
	}
	n, err := w.Write(encoded)
	if err != nil {
		return fmt.Errorf("cannot write %s result", name)
	}
	if n != len(encoded) {
		return io.ErrShortWrite
	}
	return nil
}

// projectionNumbers converts exact native integers in place so the template
// engines can compare them numerically. Other numbers retain their json.Number
// representation, which preserves their original text on output.
func projectionNumbers(value any) any {
	switch value := value.(type) {
	case map[string]any:
		for key, field := range value {
			value[key] = projectionNumbers(field)
		}
	case []any:
		for index, item := range value {
			value[index] = projectionNumbers(item)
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
