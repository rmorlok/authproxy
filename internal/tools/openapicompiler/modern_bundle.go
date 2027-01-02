package openapicompiler

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
)

// BundleModernSchema prepares one indexed OpenAPI 3.1 or 3.2 schema as a
// standalone native validator schema. It resolves static references using the
// original resource scopes and rewrites them into one local pointer space.
// Dynamic references require resource-aware validation and return an error.
// The supplied resolver must already index the source and referenced schemas.
// A failure returns no partial bundle.
func BundleModernSchema(
	ctx context.Context,
	resolver *openapisource.SchemaReferenceResolver,
	root openapisource.SchemaLocation,
	limits SchemaBundleLimits,
) (common.RawJSON, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if resolver == nil {
		return nil, errors.New("OpenAPI schema bundling requires a schema resolver")
	}
	if !limits.valid() {
		return nil, errors.New("invalid OpenAPI schema bundling limits")
	}
	if len(root.DocumentURI) > limits.JSON.MaxBytes ||
		len(root.JSONPointer) > limits.JSON.MaxBytes {
		return nil, openapisource.ErrReferenceResolutionLimit
	}

	b := modernSchemaBundler{
		resolver:            resolver,
		decodeLimits:        limits.JSON,
		remainingBytes:      limits.JSON.MaxBytes,
		remainingReferences: limits.MaxReferences,
		locations:           make(map[openapisource.SchemaLocation]string),
	}
	value, source, err := b.load(ctx, root)
	if err != nil {
		return nil, err
	}
	if object, ok := value.(map[string]any); ok {
		b.definitions, _ = object["$defs"].(map[string]any)
	}
	if err := b.prepare(ctx, value, source, "", true); err != nil {
		return nil, err
	}

	// Prepare all nodes in each new subtree before following its links. A
	// link to a sibling can then reuse the existing output location. Iterate
	// over queued links so chains of references do not grow the call stack.
	for i := 0; i < len(b.pending); i++ {
		if err := b.rewrite(ctx, b.pending[i]); err != nil {
			return nil, err
		}
		b.pending[i] = modernSchemaLink{}
	}
	if len(b.definitions) > 0 {
		value.(map[string]any)["$defs"] = b.definitions // Only objects can declare or acquire definitions.
	}
	return encodeSchemaJSON(ctx, value, limits.JSON.MaxBytes)
}

// modernSchemaLink records a static reference in a detached schema object.
// source is its original position, which determines its lexical scope.
type modernSchemaLink struct {
	source    openapisource.SchemaLocation
	reference string
	schema    map[string]any
}

// modernSchemaBundler owns the output locations and budgets for one static
// bundle. The source resolver's capture stays immutable during conversion.
type modernSchemaBundler struct {
	resolver            *openapisource.SchemaReferenceResolver
	decodeLimits        common.JSONDecodeLimits
	remainingBytes      int
	remainingReferences int
	locations           map[openapisource.SchemaLocation]string // Physical origin to output JSON Pointer.
	pending             []modernSchemaLink
	definitions         map[string]any // Authored and generated root definitions.
	nextDefinition      int            // Last generated name, including occupied names skipped.
}

// load obtains a private schema tree and charges the target JSON and location
// text before decoding. It returns the canonical physical source location.
func (b *modernSchemaBundler) load(
	ctx context.Context,
	location openapisource.SchemaLocation,
) (any, openapisource.SchemaLocation, error) {

	target, err := b.resolver.Lookup(ctx, location)
	if err != nil {
		return nil, openapisource.SchemaLocation{}, fmt.Errorf("read modern OpenAPI schema: %w", err)
	}

	if err := chargeCompilerBytes(
		&b.remainingBytes,
		len(target.Value),
		len(target.DocumentURI),
		len(target.BaseURI),
		len(target.JSONPointer),
	); err != nil {
		return nil, openapisource.SchemaLocation{}, err
	}

	value, err := decodeSchemaJSON(ctx, target.Value, b.decodeLimits)
	return value, openapisource.SchemaLocation{
		DocumentURI: target.DocumentURI,
		JSONPointer: target.JSONPointer,
	}, err
}

// prepare records source positions and normalizes a copied subtree. Resource
// IDs and anchors belong to the source index. The output is a single schema
// resource, so only its root can retain a native dialect declaration.
func (b *modernSchemaBundler) prepare(
	ctx context.Context,
	value any,
	source openapisource.SchemaLocation,
	pointer string,
	root bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if _, exists := b.locations[source]; !exists {
		b.locations[source] = pointer
	}

	schema, ok := value.(map[string]any)
	if !ok {
		if _, boolean := value.(bool); boolean {
			return nil
		}
		return openapisource.ErrInvalidSchemaLocation
	}

	if err := normalizeModernSchemaObject(schema, root); err != nil {
		return err
	}

	if _, dynamic := schema["$dynamicRef"]; dynamic {
		return fmt.Errorf("$dynamicRef: %w", ErrUnsupportedModernSchema)
	}

	delete(schema, "$id")
	delete(schema, "$anchor")
	delete(schema, "$dynamicAnchor")

	if pointer != "" {
		delete(schema, "$schema")
	}

	if raw, present := schema["$ref"]; present {
		reference, ok := raw.(string)
		if !ok {
			return errors.New("modern OpenAPI schema $ref must be a string")
		}

		if b.remainingReferences == 0 {
			return openapisource.ErrReferenceResolutionLimit
		}

		b.remainingReferences--
		b.pending = append(b.pending, modernSchemaLink{
			source:    source,
			reference: reference,
			schema:    schema,
		})
	}

	return openapisource.VisitSchemaChildren(schema, func(suffix string, child any) error {
		// Charge each copy before building a full pointer for a descendant.
		if err := chargeCompilerBytes(
			&b.remainingBytes,
			len(source.JSONPointer),
			len(pointer),
			len(suffix),
			len(suffix),
		); err != nil {
			return err
		}

		location := openapisource.SchemaLocation{
			DocumentURI: source.DocumentURI,
			JSONPointer: source.JSONPointer + suffix,
		}
		return b.prepare(ctx, child, location, pointer+suffix, false)
	})
}

// rewrite uses the indexed source scope for lookup. It materializes a schema
// only when no earlier copied subtree already contains its physical location.
func (b *modernSchemaBundler) rewrite(ctx context.Context, link modernSchemaLink) error {
	target, err := b.resolver.ResolveLocation(ctx, link.source, link.reference)
	if err != nil {
		return fmt.Errorf("resolve modern OpenAPI schema: %w", err)
	}

	pointer, exists := b.locations[target]
	if !exists {
		pointer, err = b.addDefinition(ctx, target)
		if err != nil {
			return err
		}
	}

	// The output pointer uses decoded RFC 6901 syntax. Escape it as a URI
	// fragment to preserve names that contain percent signs or spaces.
	fragment := url.URL{
		Fragment: pointer,
	}
	reference := "#" + fragment.EscapedFragment()
	if err := chargeCompilerBytes(&b.remainingBytes, len(reference)); err != nil {
		return err
	}

	link.schema["$ref"] = reference

	return nil
}

// addDefinition copies a newly reached subtree into root $defs, skipping
// any generated name already occupied by an authored definition.
func (b *modernSchemaBundler) addDefinition(
	ctx context.Context,
	target openapisource.SchemaLocation,
) (string, error) {
	value, source, err := b.load(ctx, target)
	if err != nil {
		return "", err
	}

	var name string
	for {
		b.nextDefinition++
		name = "schema" + strconv.Itoa(b.nextDefinition)
		if _, exists := b.definitions[name]; !exists {
			break
		}
	}

	pointer := "/$defs/" + name

	if err := chargeCompilerBytes(&b.remainingBytes, len(pointer)); err != nil {
		return "", err
	}

	if err := b.prepare(ctx, value, source, pointer, true); err != nil {
		return "", err
	}

	if b.definitions == nil {
		b.definitions = make(map[string]any)
	}

	b.definitions[name] = value

	return pointer, nil
}
