package validation

import (
	"context"
	"errors"

	"github.com/rmorlok/authproxy/internal/schema/common"
)

// decode applies the tool's JSON allowances and reports the tool-specific
// limit error expected by runtime callers.
func decode(ctx context.Context, raw []byte, maxBytes int, limits Limits) (any, error) {
	value, err := common.DecodeBoundedJSON(ctx, raw, common.JSONDecodeLimits{
		MaxBytes:  maxBytes,
		MaxDepth:  limits.MaxDepth,
		MaxValues: limits.MaxValues,
	})
	if errors.Is(err, common.ErrJSONDecodeLimit) {
		return nil, ErrLimit
	}
	return value, err
}
