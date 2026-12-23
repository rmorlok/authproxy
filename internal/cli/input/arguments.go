// Package input reads caller-provided arguments for CLI Tool invocations.
package input

import (
	"bytes"
	"context"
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
// Canceling ctx stops waiting on a stream or file read. A blocked read may
// continue until its source is closed or the CLI process exits. In particular,
// ownership of stdin remains with the caller.
func ReadArguments(
	ctx context.Context,
	input string,
	stdin io.Reader,
) (common.RawJSON, error) {
	var data []byte
	var err error
	
	switch {
	case input == "-" || input == "@-":
		if stdin == nil {
			return nil, errors.New("cannot read invocation arguments from stdin")
		}
		data, err = readWithContext(ctx, func() ([]byte, error) {
			return io.ReadAll(stdin)
		}, "cannot read invocation arguments from stdin")
	case strings.HasPrefix(input, "@"):
		if len(input) == 1 {
			return nil, errors.New("invocation argument file path is required")
		}
		data, err = readWithContext(ctx, func() ([]byte, error) {
			return os.ReadFile(input[1:])
		}, "cannot read invocation argument file")
	default:
		data = []byte(input)
	}
	if err != nil {
		return nil, err
	}

	// Validate the entire document without decoding numbers or other values.
	// Checking the first non-whitespace byte ensures the root is an object.
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(data) {
		return nil, errors.New("invocation arguments must be a single JSON object")
	}

	return common.RawJSON(data), nil
}

// readWithContext waits for a possibly blocking read or cancellation. The
// buffered result lets a canceled read finish without waiting for its caller.
// Only the context error or a fixed diagnostic is returned on failure.
func readWithContext(
	ctx context.Context,
	read func() ([]byte, error), readError string,
) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	type readResult struct {
		data []byte
		err  error
	}
	var result readResult

	if ctx.Done() == nil {
		result.data, result.err = read()
	} else {
		done := make(chan readResult, 1)
		go func() {
			data, err := read()
			done <- readResult{data: data, err: err}
		}()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result = <-done:
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if result.err != nil {
		return nil, errors.New(readError)
	}

	return result.data, nil
}
