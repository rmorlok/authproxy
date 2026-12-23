// Package input reads caller-provided arguments for CLI Tool invocations.
package input

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/rmorlok/authproxy/internal/schema/common"
)

// ReadArguments reads a single JSON object from inline input, an @file path,
// or stdin when the input is - or @-. An empty input is invalid; commands can
// use {} as their default for invocations without arguments. The returned JSON
// preserves the original bytes and leaves schema validation to the server.
// Errors omit argument contents and filesystem paths.
func ReadArguments(input string, stdin io.Reader) (common.RawJSON, error) {
	var data []byte
	switch {
	case input == "-" || input == "@-":
		if stdin == nil {
			return nil, errors.New("cannot read invocation arguments from stdin")
		}
		var err error
		data, err = io.ReadAll(stdin)
		if err != nil {
			return nil, errors.New("cannot read invocation arguments from stdin")
		}
	case strings.HasPrefix(input, "@"):
		if len(input) == 1 {
			return nil, errors.New("invocation argument file path is required")
		}
		var err error
		data, err = os.ReadFile(input[1:])
		if err != nil {
			return nil, errors.New("cannot read invocation argument file")
		}
	default:
		data = []byte(input)
	}

	// Validate the entire document without decoding numbers or other values.
	// Checking the first non-whitespace byte ensures the root is an object.
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(data) {
		return nil, errors.New("invocation arguments must be a single JSON object")
	}

	return common.RawJSON(data), nil
}
