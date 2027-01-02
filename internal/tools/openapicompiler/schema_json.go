package openapicompiler

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/rmorlok/authproxy/internal/schema/common"
)

// decodeSchemaJSON owns the decoded tree and keeps private source text out
// of parse errors. Limits and cancellation remain distinguishable.
func decodeSchemaJSON(
	ctx context.Context,
	raw common.RawJSON,
	limits common.JSONDecodeLimits,
) (any, error) {
	value, err := common.DecodeBoundedJSON(ctx, raw, limits)
	if err == nil {
		return value, nil
	}

	switch {
	case errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, common.ErrJSONDecodeLimit):
		return nil, err
	default:
		return nil, errors.New("invalid OpenAPI schema JSON")
	}
}

// encodeSchemaJSON applies the output byte limit to the converted tree and
// checks the caller's deadline around JSON serialization.
func encodeSchemaJSON(
	ctx context.Context,
	value any,
	maxBytes int,
) (common.RawJSON, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("OpenAPI schema could not be encoded as JSON")
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(encoded) > maxBytes {
		return nil, common.ErrJSONDecodeLimit
	}

	return common.RawJSON(encoded), nil
}
