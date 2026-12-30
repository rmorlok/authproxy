package openapicompiler

import (
	"context"
	"fmt"

	"github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
)

// SelectedOperation pairs an operation with the stable source key used to
// derive its generated Tool identity. Source locations and JSON are shared
// with the discovery inventory and remain read-only.
type SelectedOperation struct {
	Operation
	SourceKey string // Exact identity after applying any override.
}

// operationTarget matches overrides against the exact wire method and the
// entry document's path, even when the Path Item was resolved elsewhere.
type operationTarget struct {
	method string
	path   string
}

// SelectOperations applies exact operationId filters to a discovered inventory
// and returns the selected operations in inventory order. An override takes
// precedence over the authored ID, followed by the method and path fallback.
// Selectors, override targets, and final keys are checked against the entire
// inventory before returning any result. maxFallbackBytes bounds the bytes
// allocated for fallback strings, including those of excluded operations.
func SelectOperations(
	ctx context.Context,
	operations []Operation,
	filter *toolsets.OpenAPIOperationFilter,
	overrides []toolsets.OpenAPISourceKeyOverride,
	maxFallbackBytes int,
) ([]SelectedOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxFallbackBytes < 0 {
		return nil, fmt.Errorf("invalid OpenAPI fallback source key byte limit: %w", openapisource.ErrReferenceResolutionLimit)
	}
	if err := filter.Validate(nil); err != nil {
		return nil, fmt.Errorf("invalid OpenAPI operation filter: %w", err)
	}

	ids := make(map[string]struct{})
	// An empty map value marks a discovered target without an override.
	overrideKeys := make(map[operationTarget]string, len(operations))
	for i, operation := range operations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		target := operationTarget{
			method: operation.Method,
			path:   operation.Path,
		}
		if _, exists := overrideKeys[target]; exists {
			return nil, fmt.Errorf("OpenAPI operation %d duplicates a method and path", i+1)
		}

		overrideKeys[target] = ""
		if operation.OperationID != "" {
			if _, exists := ids[operation.OperationID]; exists {
				return nil, fmt.Errorf("OpenAPI operation %d duplicates an operationId", i+1)
			}
			ids[operation.OperationID] = struct{}{}
		}
	}

	var include, exclude map[string]struct{}
	if filter != nil {
		var err error
		include, err = operationFilterIDs(
			ctx,
			ids,
			filter.IncludeOperationIDs,
			"includeOperationIds", // field
		)
		if err != nil {
			return nil, err
		}

		exclude, err = operationFilterIDs(
			ctx,
			ids,
			filter.ExcludeOperationIDs,
			"excludeOperationIds", // field
		)
		if err != nil {
			return nil, err
		}
	}

	for i, override := range overrides {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if err := override.Validate(nil); err != nil {
			return nil, fmt.Errorf("invalid OpenAPI sourceKeyOverrides[%d]: %w", i, err)
		}

		target := operationTarget{
			method: override.Method,
			path:   override.Path,
		}
		key, exists := overrideKeys[target]
		if !exists {
			return nil, fmt.Errorf("OpenAPI sourceKeyOverrides[%d] matches no operation", i)
		}
		if key != "" {
			return nil, fmt.Errorf("OpenAPI sourceKeyOverrides[%d] duplicates a method and path", i)
		}

		overrideKeys[target] = override.SourceKey
	}

	var selected []SelectedOperation
	keys := make(map[string]struct{}, len(operations))
	for i, operation := range operations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		key := overrideKeys[operationTarget{
			method: operation.Method,
			path:   operation.Path,
		}]
		if key == "" {
			key = operation.OperationID
		}
		if key == "" {
			// A referenced Path Item can serve a long entry-document route.
			// Count each copy of that route before allocating its fallback key.
			if err := chargeCompilerBytes(
				&maxFallbackBytes,
				len(operation.Method),
				1,
				len(operation.Path),
			); err != nil {
				return nil, fmt.Errorf("OpenAPI operation %d exceeds the fallback source key byte limit: %w", i+1, err)
			}

			key = operation.Method + " " + operation.Path
		}

		// Use final keys for all operations so collisions cannot be hidden by
		// a filter, and overrides can move an existing key to another target.
		if _, exists := keys[key]; exists {
			return nil, fmt.Errorf("OpenAPI operation %d has a duplicate source key", i+1)
		}

		keys[key] = struct{}{}

		_, included := include[operation.OperationID]
		_, excluded := exclude[operation.OperationID]
		if (include == nil || included) && !excluded {
			selected = append(selected, SelectedOperation{
				Operation: operation,
				SourceKey: key,
			})
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return selected, nil
}

// operationFilterIDs checks that each authored selector names a discovered
// operation and builds a lookup set. Nil preserves an omitted filter list.
func operationFilterIDs(
	ctx context.Context,
	known map[string]struct{},
	ids *[]string,
	field string,
) (map[string]struct{}, error) {
	if ids == nil {
		return nil, nil
	}

	set := make(map[string]struct{}, len(*ids))

	for i, id := range *ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if _, exists := known[id]; !exists {
			return nil, fmt.Errorf("OpenAPI %s[%d] matches no operationId", field, i)
		}

		set[id] = struct{}{}
	}

	return set, nil
}
