package openapicompiler

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
)

// pathItemLocation identifies the physical object so aliases of the same
// captured document participate in the same cycle check.
type pathItemLocation struct {
	documentURI string
	pointer     string
}

// resolvePathItem follows a chain of Path Item references inside the source
// capture. It keeps the final object's physical location so later compiler
// stages can interpret relative references and inherited parameters there.
// Each visited object's JSON and copied location consume the shared byte
// allowance. The depth limit bounds reference hops.
func resolvePathItem(
	ctx context.Context,
	resolver *openapisource.ReferenceResolver,
	pathItem openapisource.ReferenceTarget,
	limits common.JSONDecodeLimits,
	remainingBytes *int,
) (openapisource.ReferenceTarget, map[string]any, error) {
	var visited map[pathItemLocation]struct{}
	for hops := 0; ; hops++ {
		if err := chargeDiscoveryBytes(
			remainingBytes,
			len(pathItem.Value),
			len(pathItem.JSONPointer),
		); err != nil {
			return openapisource.ReferenceTarget{}, nil, err
		}

		value, err := common.DecodeBoundedJSON(ctx, pathItem.Value, limits)
		if err != nil {
			switch {
			case errors.Is(err, context.Canceled),
				errors.Is(err, context.DeadlineExceeded):
				return openapisource.ReferenceTarget{}, nil, err
			case errors.Is(err, common.ErrJSONDecodeLimit):
				return openapisource.ReferenceTarget{}, nil, openapisource.ErrReferenceResolutionLimit
			default:
				return openapisource.ReferenceTarget{}, nil, errors.New("invalid OpenAPI Path Item JSON")
			}
		}

		object, ok := value.(map[string]any)
		if !ok {
			return openapisource.ReferenceTarget{}, nil, errors.New("OpenAPI Path Item must be an object")
		}

		reference, present := object["$ref"]
		if !present {
			return pathItem, object, nil
		}

		uri, ok := reference.(string)
		if !ok {
			return openapisource.ReferenceTarget{}, nil, errors.New("OpenAPI Path Item $ref must be a string")
		}

		// OpenAPI leaves overlapping adjacent fields undefined. Requiring a
		// standalone reference preserves one physical origin for the entire
		// Path Item.
		for field := range object {
			if field != "$ref" && !strings.HasPrefix(field, "x-") {
				return openapisource.ReferenceTarget{}, nil, errors.New("OpenAPI Path Item reference has unsupported sibling fields")
			}
		}

		location := pathItemLocation{
			documentURI: pathItem.DocumentURI,
			pointer:     pathItem.JSONPointer,
		}

		if _, repeated := visited[location]; repeated {
			return openapisource.ReferenceTarget{}, nil, errors.New("OpenAPI Path Item reference cycle")
		}

		if hops >= limits.MaxDepth {
			return openapisource.ReferenceTarget{}, nil, openapisource.ErrReferenceResolutionLimit
		}

		if visited == nil {
			visited = make(map[pathItemLocation]struct{})
		}

		visited[location] = struct{}{}

		// Resolve from the referring document's base. The resolver uses only
		// captured documents, and its errors omit private URIs and values.
		target, err := resolver.Resolve(ctx, pathItem.DocumentURI, uri)
		if err != nil {
			return openapisource.ReferenceTarget{}, nil, fmt.Errorf("resolve OpenAPI Path Item reference: %w", err)
		}

		// Resolve renders a new base URI string even when another route uses
		// the same captured document. Charge each copy before the next hop.
		if err := chargeDiscoveryBytes(remainingBytes, len(target.BaseURI)); err != nil {
			return openapisource.ReferenceTarget{}, nil, err
		}

		pathItem = *target
	}
}
