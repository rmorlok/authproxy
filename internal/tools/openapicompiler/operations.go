// Package openapicompiler prepares operations from captured OpenAPI documents.
package openapicompiler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
)

// Operation describes one method on a path from the entry document. Path and
// Method identify the addressed endpoint even if it references a Path Item
// elsewhere. The locations and their JSON are private compiler input.
type Operation struct {
	Method      string // Exact HTTP method token sent on the wire.
	Path        string // Exact entry-document paths key, including template names.
	OperationID string // Exact authored operationId, or empty when omitted.

	// Location contains the physical Operation Object and the base for its refs.
	Location openapisource.ReferenceTarget
	// PathItem contains the owning Path Item Object, including inherited settings.
	// Its bytes are shared by sibling operations and must be treated as read-only.
	PathItem openapisource.ReferenceTarget
}

// operationVersion determines which Path Item fields have operation semantics.
type operationVersion int

const (
	swagger2 operationVersion = iota
	openAPI30
	openAPI31
	openAPI32
)

// fixedMethods maps the exact wire method to the version that introduced it.
// Its lowercase spelling is the fixed field name on a Path Item Object.
var fixedMethods = map[string]operationVersion{
	"DELETE":  swagger2,
	"GET":     swagger2,
	"HEAD":    swagger2,
	"OPTIONS": swagger2,
	"PATCH":   swagger2,
	"POST":    swagger2,
	"PUT":     swagger2,
	"TRACE":   openAPI30,
	"QUERY":   openAPI32,
}

// orderedFixedMethods makes validation deterministic when multiple fixed fields
// contain errors, independently of Go map iteration order.
var orderedFixedMethods = slices.Sorted(maps.Keys(fixedMethods))

// DiscoverOperations enumerates the entry document's paths in path and wire
// method order. It follows Path Item references within the supplied capture
// and validates the operation identities before any later selection. A failure
// returns no partial inventory. Path Item visits, copied source locations,
// and operation JSON share the JSON byte limit.
func DiscoverOperations(
	ctx context.Context,
	source *openapisource.Normalized,
	limits openapisource.ReferenceLimits,
) ([]Operation, error) {
	resolver, err := openapisource.NewReferenceResolver(ctx, source, limits)
	if err != nil {
		return nil, err
	}

	version, err := operationDocumentVersion(source.Version)
	if err != nil {
		return nil, err
	}

	pathsLocation, err := resolver.Resolve(ctx, "", "#/paths")
	if errors.Is(err, openapisource.ErrReferenceTargetNotFound) && version >= openAPI31 {
		return nil, nil // Components-only and webhook-only descriptions may omit paths.
	}
	if err != nil {
		return nil, fmt.Errorf("read OpenAPI paths: %w", err)
	}

	// The resolver already checked the capture's JSON, depth, and value limits.
	// Read the Path Items as raw values so each can be resolved independently.
	var paths map[string]common.RawJSON
	if err := json.Unmarshal(pathsLocation.Value, &paths); err != nil || paths == nil {
		return nil, errors.New("OpenAPI paths must be an object")
	}

	var operations []Operation
	ids := make(map[string]struct{})
	remainingBytes := limits.JSON.MaxBytes
	for i, path := range slices.Sorted(maps.Keys(paths)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if strings.HasPrefix(path, "x-") {
			continue
		}

		if !strings.HasPrefix(path, "/") {
			return nil, errors.New("OpenAPI paths keys must start with /")
		}

		pathItem := openapisource.ReferenceTarget{
			DocumentURI: pathsLocation.DocumentURI,
			BaseURI:     pathsLocation.BaseURI,
			JSONPointer: pathsLocation.JSONPointer + "/" + openapisource.EscapeReferencePointerToken(path),
			Value:       paths[path],
		}
		pathItem, object, err := resolvePathItem(
			ctx,
			resolver,
			pathItem,
			limits.JSON,
			&remainingBytes,
		)
		if err != nil {
			// The ordinal is stable and keeps authored paths and URIs private.
			return nil, fmt.Errorf("OpenAPI path item %d: %w", i+1, err)
		}

		operations, err = appendPathOperations(
			ctx,
			operations,
			ids,
			path,
			pathItem,
			object,
			version,
			&remainingBytes,
		)
		if err != nil {
			return nil, fmt.Errorf("OpenAPI path item %d: %w", i+1, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return operations, nil
}

// chargeDiscoveryBytes accounts for each copied value in the shared byte
// allowance. Checking lengths separately avoids overflowing their sum.
func chargeDiscoveryBytes(remaining *int, sizes ...int) error {
	for _, size := range sizes {
		if size > *remaining {
			return openapisource.ErrReferenceResolutionLimit
		}
		*remaining -= size
	}
	return nil
}

// operationDocumentVersion selects the operation semantics for a version
// already checked by source normalization or snapshot decoding.
func operationDocumentVersion(version string) (operationVersion, error) {
	switch {
	case version == "2.0":
		return swagger2, nil
	case strings.HasPrefix(version, "3.0."):
		return openAPI30, nil
	case strings.HasPrefix(version, "3.1."):
		return openAPI31, nil
	case version == "3.2.0", version == "3.2.1":
		return openAPI32, nil
	default:
		return 0, errors.New("unsupported OpenAPI operation discovery version")
	}
}

// pathOperation identifies an Operation Object relative to its Path Item.
type pathOperation struct {
	value         any
	pointerSuffix string
}

// appendPathOperations collects the version's operation fields and appends the
// valid objects in exact wire method order. The ids set spans all root paths.
func appendPathOperations(
	ctx context.Context,
	operations []Operation,
	ids map[string]struct{},
	path string,
	pathItem openapisource.ReferenceTarget,
	object map[string]any,
	version operationVersion,
	remainingBytes *int,
) ([]Operation, error) {
	entries := make(map[string]pathOperation)
	for _, method := range orderedFixedMethods {
		field := strings.ToLower(method)
		if value, present := object[field]; present {
			if version < fixedMethods[method] {
				return nil, fmt.Errorf("OpenAPI %s operation requires a later document version", method)
			}
			entries[method] = pathOperation{value: value, pointerSuffix: "/" + field}
		}
	}
	if additional, present := object["additionalOperations"]; present {
		if version < openAPI32 {
			return nil, errors.New("additionalOperations requires OpenAPI 3.2")
		}
		if err := addAdditionalOperations(ctx, entries, additional); err != nil {
			return nil, err
		}
	}

	for _, method := range slices.Sorted(maps.Keys(entries)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		entry := entries[method]
		operation, err := newOperation(
			method,
			path,
			pathItem,
			entry,
			ids,
			remainingBytes,
		)
		if err != nil {
			return nil, err
		}

		operations = append(operations, operation)
	}

	return operations, nil
}

// addAdditionalOperations admits exact case-sensitive HTTP method tokens.
// OpenAPI 3.2 reserves its fixed wire methods even if their fields are absent.
func addAdditionalOperations(ctx context.Context, entries map[string]pathOperation, value any) error {
	additional, ok := value.(map[string]any)
	if !ok {
		return errors.New("OpenAPI additionalOperations must be an object")
	}

	for _, method := range slices.Sorted(maps.Keys(additional)) {
		if err := ctx.Err(); err != nil {
			return err
		}

		if !tools.IsHTTPToken(method) {
			return errors.New("OpenAPI additionalOperations keys must be HTTP method tokens")
		}

		if _, reserved := fixedMethods[method]; reserved {
			return errors.New("OpenAPI additionalOperations cannot contain a fixed method")
		}

		entries[method] = pathOperation{
			value:         additional[method],
			pointerSuffix: "/additionalOperations/" + openapisource.EscapeReferencePointerToken(method),
		}
	}

	return nil
}

// newOperation preserves the authored fields and validates the name before
// storing the physical location within the byte allowance. Errors avoid
// authored text.
func newOperation(
	method, path string,
	pathItem openapisource.ReferenceTarget,
	entry pathOperation,
	ids map[string]struct{},
	remainingBytes *int,
) (Operation, error) {
	object, ok := entry.value.(map[string]any)
	if !ok {
		return Operation{}, errors.New("OpenAPI operation must be an object")
	}

	var operationID string
	if value, present := object["operationId"]; present {
		operationID, ok = value.(string)
		if !ok || strings.TrimSpace(operationID) == "" {
			return Operation{}, errors.New("OpenAPI operationId must be a nonblank string")
		}

		if _, duplicate := ids[operationID]; duplicate {
			return Operation{}, errors.New("duplicate OpenAPI operationId")
		}

		ids[operationID] = struct{}{}
	}

	// Each operation owns its full pointer. Charge both parts before copying
	// the shared prefix so a long Path Item cannot multiply across methods.
	if err := chargeDiscoveryBytes(remainingBytes, len(pathItem.JSONPointer), len(entry.pointerSuffix)); err != nil {
		return Operation{}, err
	}

	raw, err := json.Marshal(object)
	if err != nil {
		return Operation{}, errors.New("OpenAPI operation could not be encoded as JSON")
	}
	if err := chargeDiscoveryBytes(remainingBytes, len(raw)); err != nil {
		return Operation{}, err
	}

	location := pathItem
	location.JSONPointer += entry.pointerSuffix
	location.Value = common.RawJSON(raw)
	return Operation{
		Method:      method,
		Path:        path,
		OperationID: operationID,
		Location:    location,
		PathItem:    pathItem,
	}, nil
}
