package common

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

// ErrJSONDecodeLimit indicates an invalid decode limit or data that exceeds
// the byte, nesting, value count, or numeric expansion budget.
var ErrJSONDecodeLimit = errors.New("JSON decode limit exceeded")

// JSONDecodeLimits bounds one JSON value before and during decoding.
type JSONDecodeLimits struct {
	MaxBytes  int // Input bytes, including leading and trailing whitespace.
	MaxDepth  int // Enclosing containers, including the root if it is a container.
	MaxValues int // Scalars and containers. Object keys are excluded.
}

// jsonReader constructs a private JSON tree with limits checked before each
// value/container allocation. A reader belongs to one decode call.
type jsonReader struct {
	decoder *json.Decoder    // Token decoder preserves number spelling with UseNumber.
	ctx     context.Context  // Cancellation is checked between tokens.
	limits  JSONDecodeLimits // Depth and value count bounds.
	values  int              // Values already charged, including open containers.
}

// DecodeBoundedJSON reads one UTF-8 JSON value, retaining each number's spelling.
// Limits must be positive. The returned value owns its decoded storage. The
// decoder rejects duplicate object keys and checks cancellation between tokens.
func DecodeBoundedJSON(ctx context.Context, raw []byte, limits JSONDecodeLimits) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limits.MaxBytes <= 0 || limits.MaxDepth <= 0 || limits.MaxValues <= 0 || len(raw) > limits.MaxBytes {
		return nil, ErrJSONDecodeLimit
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("invalid JSON encoding")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	r := jsonReader{decoder: decoder, ctx: ctx, limits: limits}
	value, err := r.read(0)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("expected one JSON value")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return value, nil
}

// read charges a value before decoding it. depth counts its enclosing
// containers, so scalar children do not add a level of container nesting.
func (r *jsonReader) read(depth int) (any, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if r.values >= r.limits.MaxValues {
		return nil, ErrJSONDecodeLimit
	}
	r.values++
	token, err := r.decoder.Token()
	if err != nil {
		return nil, err
	}
	switch value := token.(type) {
	case json.Delim:
		if depth >= r.limits.MaxDepth {
			return nil, ErrJSONDecodeLimit
		}
		switch value {
		case '{':
			object := make(map[string]any)
			for r.decoder.More() {
				key, err := r.decoder.Token()
				if err != nil {
					return nil, err
				}
				name, ok := key.(string)
				if !ok {
					return nil, errors.New("expected object key")
				}
				// Reject duplicates instead of silently overwriting a property.
				if _, exists := object[name]; exists {
					return nil, errors.New("duplicate object key")
				}
				child, err := r.read(depth + 1)
				if err != nil {
					return nil, err
				}
				object[name] = child
			}
			if _, err := r.decoder.Token(); err != nil {
				return nil, err
			}
			return object, nil
		case '[':
			array := make([]any, 0)
			for r.decoder.More() {
				child, err := r.read(depth + 1)
				if err != nil {
					return nil, err
				}
				array = append(array, child)
			}
			if _, err := r.decoder.Token(); err != nil {
				return nil, err
			}
			return array, nil
		default:
			return nil, errors.New("unexpected JSON delimiter")
		}
	case json.Number:
		if !JSONNumberWithinLimit(value) {
			return nil, ErrJSONDecodeLimit
		}
	}
	return token, nil
}
