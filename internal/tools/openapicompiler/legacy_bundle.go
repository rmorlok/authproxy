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

// LegacySchemaBundleLimits bounds the work required to bundle one schema.
// JSON limits depth and values per target. Its MaxBytes charges all resolved
// target JSON and copied location text, and separately caps the final bundle.
type LegacySchemaBundleLimits struct {
	JSON          common.JSONDecodeLimits
	MaxReferences int // Total schema reference edges, including repeated links.
}

// BundleLegacySchema converts a selected Swagger 2.0 or OpenAPI 3.0 schema
// into a self-contained JSON Schema 2020-12 value. It resolves legacy refs
// from their original documents in the capture and assigns generated local
// pointers before compiling targets, preserving recursive links. A captured
// document's version takes precedence over the referring schema's version.
// The resolver performs no I/O. A failure returns no partial bundle.
func BundleLegacySchema(
	ctx context.Context,
	resolver *openapisource.ReferenceResolver,
	root openapisource.SchemaLocation,
	limits LegacySchemaBundleLimits,
) (common.RawJSON, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if resolver == nil {
		return nil, errors.New("OpenAPI schema bundling requires a source resolver")
	}

	if limits.JSON.MaxBytes <= 0 || limits.JSON.MaxDepth <= 0 ||
		limits.JSON.MaxValues <= 0 || limits.MaxReferences <= 0 {
		return nil, errors.New("invalid OpenAPI schema bundling limits")
	}

	if len(root.DocumentURI) > limits.JSON.MaxBytes ||
		len(root.JSONPointer) > limits.JSON.MaxBytes {
		return nil, openapisource.ErrReferenceResolutionLimit
	}

	version, err := resolver.OpenAPIVersion(root.DocumentURI)
	if err != nil {
		return nil, err
	}

	if version == "" && root.DocumentURI != "" {
		version, err = resolver.OpenAPIVersion("")
		if err != nil {
			return nil, err
		}
	}

	family, err := legacySchemaVersion(version)
	if err != nil {
		return nil, err
	}

	bundler := legacySchemaBundler{
		resolver:            resolver,
		decodeLimits:        limits.JSON,
		remainingBytes:      limits.JSON.MaxBytes,
		remainingReferences: limits.MaxReferences,
		locations:           make(map[legacySchemaIdentity]string),
		links:               make(map[legacySchemaLink]string),
	}

	// SchemaLocation contains a decoded JSON Pointer. Render it as a URI
	// fragment so percent signs and other literal pointer characters survive.
	fragment := url.URL{
		Fragment: root.JSONPointer,
	}

	target, identity, err := bundler.resolve(
		ctx,
		root.DocumentURI,
		fragment.String(),
		family,
	)
	if err != nil {
		return nil, err
	}

	bundler.locations[identity] = "#"

	result, err := bundler.convert(ctx, target, identity.family)
	if err != nil {
		return nil, err
	}

	// Convert queued definitions iteratively. Links can append definitions
	// without growing the call stack with the length of a reference chain.
	if len(bundler.pending) > 0 {
		definitions := make(map[string]any, len(bundler.pending))
		for len(bundler.pending) > 0 {
			definition := bundler.pending[0]
			bundler.pending[0] = legacySchemaDefinition{}
			bundler.pending = bundler.pending[1:]

			schema, err := bundler.convert(
				ctx,
				definition.target,
				definition.family,
			)
			if err != nil {
				return nil, fmt.Errorf("bundle OpenAPI definition %s: %w", definition.name, err)
			}
			definitions[definition.name] = schema
		}

		result["$defs"] = definitions
	}

	return encodeSchemaJSON(ctx, result, limits.JSON.MaxBytes)
}

// legacySchemaIdentity identifies a normalized definition by physical
// location and effective dialect. A headerless fragment can be interpreted
// under either legacy dialect when reached from different documents.
type legacySchemaIdentity struct {
	openapisource.SchemaLocation
	family documentVersion
}

// legacySchemaLink keys cached lookups by the original document, spelling,
// and fallback dialect. Equivalent spellings can share a definition.
type legacySchemaLink struct {
	documentURI string
	reference   string
	family      documentVersion
}

// legacySchemaDefinition is a local definition whose identity has already
// been assigned, allowing subsequent references to it before conversion.
type legacySchemaDefinition struct {
	target *openapisource.ReferenceTarget
	family documentVersion
	name   string
}

// legacySchemaBundler owns one bundle's pending definitions and work limits.
type legacySchemaBundler struct {
	resolver            *openapisource.ReferenceResolver
	decodeLimits        common.JSONDecodeLimits
	remainingBytes      int
	remainingReferences int
	locations           map[legacySchemaIdentity]string // Physical identity to local pointer.
	links               map[legacySchemaLink]string     // Exact authored link to local pointer.
	pending             []legacySchemaDefinition
}

// resolve charges the serialized lookup before deduplication. Many different
// addresses can select the same large schema and repeat the serialization.
func (b *legacySchemaBundler) resolve(
	ctx context.Context,
	documentURI, reference string,
	family documentVersion,
) (*openapisource.ReferenceTarget, legacySchemaIdentity, error) {
	target, err := b.resolver.Resolve(ctx, documentURI, reference)
	if err != nil {
		return nil, legacySchemaIdentity{}, fmt.Errorf("resolve legacy OpenAPI schema: %w", err)
	}

	if err := chargeCompilerBytes(
		&b.remainingBytes,
		len(target.Value),
		len(target.DocumentURI),
		len(target.BaseURI),
		len(target.JSONPointer),
	); err != nil {
		return nil, legacySchemaIdentity{}, err
	}

	version, err := b.resolver.OpenAPIVersion(target.DocumentURI)
	if err != nil {
		return nil, legacySchemaIdentity{}, err
	}

	if version != "" {
		family, err = legacySchemaVersion(version)
		if err != nil {
			return nil, legacySchemaIdentity{}, err
		}
	}

	return target, legacySchemaIdentity{
		SchemaLocation: openapisource.SchemaLocation{
			DocumentURI: target.DocumentURI,
			JSONPointer: target.JSONPointer,
		},
		family: family,
	}, nil
}

// convert applies the legacy dialect while rewriting schema references from
// the source document. The schema converter walks properties in stable order.
func (b *legacySchemaBundler) convert(
	ctx context.Context,
	target *openapisource.ReferenceTarget,
	family documentVersion,
) (map[string]any, error) {
	value, err := decodeSchemaJSON(ctx, target.Value, b.decodeLimits)
	if err != nil {
		return nil, err
	}

	if err := convertLegacySchemaNode(
		ctx,
		value,
		family,
		func(reference string) (string, error) {
			return b.rewrite(
				ctx,
				legacySchemaLink{
					documentURI: target.DocumentURI,
					reference:   reference,
					family:      family,
				},
			)
		},
	); err != nil {
		return nil, err
	}

	return value.(map[string]any), nil // Legacy conversion admits objects only.
}

// rewrite maps a schema link to a generated local reference. Assigning the
// pointer before the target is converted breaks traversal cycles.
func (b *legacySchemaBundler) rewrite(
	ctx context.Context,
	link legacySchemaLink,
) (string, error) {
	if b.remainingReferences == 0 {
		return "", openapisource.ErrReferenceResolutionLimit
	}

	b.remainingReferences--

	if local, exists := b.links[link]; exists {
		return local, nil
	}

	target, identity, err := b.resolve(
		ctx,
		link.documentURI,
		link.reference,
		link.family,
	)
	if err != nil {
		return "", err
	}

	local, exists := b.locations[identity]
	if !exists {
		name := "schema" + strconv.Itoa(len(b.locations))
		local = "#/$defs/" + name
		b.locations[identity] = local
		b.pending = append(b.pending, legacySchemaDefinition{
			target: target,
			family: identity.family,
			name:   name,
		})
	}

	b.links[link] = local

	return local, nil
}
