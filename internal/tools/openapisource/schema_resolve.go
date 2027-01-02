package openapisource

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

// ErrInvalidSchemaLocation indicates that a declared schema location or
// schema-valued keyword did not identify an object or boolean schema.
var ErrInvalidSchemaLocation = errors.New("invalid OpenAPI schema location")

// ErrInvalidSchemaIdentifier indicates a $id that cannot name a resource.
var ErrInvalidSchemaIdentifier = errors.New("invalid OpenAPI schema identifier")

// ErrInvalidSchemaAnchor indicates an invalid $anchor or $dynamicAnchor name.
var ErrInvalidSchemaAnchor = errors.New("invalid OpenAPI schema anchor")

// SchemaLocation identifies a schema by its physical location in the capture.
// An empty document URI selects the entry document. The pointer uses decoded
// RFC 6901 syntax, with an empty pointer identifying a whole schema document.
type SchemaLocation struct {
	DocumentURI string
	JSONPointer string
}

// SchemaTarget is an indexed Schema Object or boolean schema with its
// effective source dialect. The embedded target retains the private original
// JSON and location for resolving any further references in the capture.
type SchemaTarget struct {
	ReferenceTarget
	Dialect string // Authored identifier when declared, otherwise the inherited or built-in default.
}

// SchemaReferenceLimits bounds the work and retained text of indexing. Root
// declarations and unique indexed schemas each fit MaxSchemas. MaxIndexBytes
// charges full pointers, identifier text and URI keys, and anchor names.
type SchemaReferenceLimits struct {
	MaxSchemas    int
	MaxIndexBytes int
}

// SchemaReferenceResolver resolves schema links against selected schemas in a
// captured document resolver. It is read-only after indexing and safe for
// concurrent lookups. The two index types share the immutable document data.
type SchemaReferenceResolver struct {
	documents *ReferenceResolver
	schemas   map[schemaLocation]indexedSchema
	scopes    map[*referenceDocument]*schemaScope // Scope reached via a document alias.
	ids       map[string]*schemaScope             // Scope reached via a canonical $id.
}

// schemaLocation identifies one node using the shared document object, so
// alternate URIs for that document map to the same location.
type schemaLocation struct {
	document *referenceDocument
	pointer  string
}

// schemaScope is the document or nested resource that supplies the reference
// base and its anchor namespace. root makes pointers relative to that resource.
type schemaScope struct {
	root    schemaLocation
	base    *url.URL
	value   any
	anchors map[string]string // Decoded anchor name to physical schema pointer.
}

// indexedSchema associates a recognized schema value with its lexical scope
// and dialect. Roots can share a document reference scope and use different
// dialects without declaring $id.
type indexedSchema struct {
	value   any
	scope   *schemaScope
	dialect string
}

// Lookup returns an indexed schema by its physical location and preserves
// the dialect and reference base it inherited there.
func (r *SchemaReferenceResolver) Lookup(
	ctx context.Context,
	location SchemaLocation,
) (*SchemaTarget, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	document, err := r.documents.documentByURI(location.DocumentURI)
	if err != nil {
		return nil, err
	}

	return r.lookup(ctx, schemaLocation{document, location.JSONPointer})
}

// Resolve follows one schema URI reference from an indexed physical location.
// Pointers and anchor names are interpreted within the selected resource.
// The result retains its physical location, source dialect, and lexical base.
// This is static lookup, including the static target of a dynamic anchor.
// It preserves any links inside the target for the compiler to handle.
func (r *SchemaReferenceResolver) Resolve(
	ctx context.Context,
	from SchemaLocation,
	reference string,
) (*SchemaTarget, error) {
	target, err := r.resolveLocation(ctx, from, reference)
	if err != nil {
		return nil, err
	}
	return r.lookup(ctx, target)
}

// ResolveLocation follows a static schema reference without serializing its
// target. The returned physical location is suitable for Lookup and remains
// the same when different reference spellings reach the same schema.
func (r *SchemaReferenceResolver) ResolveLocation(
	ctx context.Context,
	from SchemaLocation,
	reference string,
) (SchemaLocation, error) {
	target, err := r.resolveLocation(ctx, from, reference)
	if err != nil {
		return SchemaLocation{}, err
	}

	return SchemaLocation{
		DocumentURI: target.document.uri,
		JSONPointer: target.pointer,
	}, nil
}

// resolveLocation selects an indexed target using the source schema's base
// and the destination resource's pointer or anchor table.
func (r *SchemaReferenceResolver) resolveLocation(
	ctx context.Context,
	from SchemaLocation,
	reference string,
) (schemaLocation, error) {
	if err := ctx.Err(); err != nil {
		return schemaLocation{}, err
	}

	document, err := r.documents.documentByURI(from.DocumentURI)
	if err != nil {
		return schemaLocation{}, err
	}

	schema, ok := r.schemas[schemaLocation{document, from.JSONPointer}]
	if !ok {
		return schemaLocation{}, ErrReferenceTargetNotFound
	}

	ref, err := parseReferenceURI(reference)
	if err != nil {
		return schemaLocation{}, err
	}

	scope := schema.scope
	fragment := ref.Fragment

	// Empty and fragment-only references already address the lexical scope.
	// Avoid rebuilding its URI on every local link in a large resource.
	if reference != "" && !strings.HasPrefix(reference, "#") {
		resolved, err := resolveDocumentURI(scope.base, ref)
		if err != nil {
			return schemaLocation{}, err
		}
		if resolved.IsAbs() {
			scope, err = r.scopeByURI(resolved)
			if err != nil {
				return schemaLocation{}, err
			}
		}
		fragment = resolved.Fragment
	}

	target, err := scope.targetLocation(ctx, fragment)
	if err != nil {
		return schemaLocation{}, err
	}
	if _, ok := r.schemas[target]; !ok {
		return schemaLocation{}, ErrReferenceTargetNotFound
	}

	return target, nil
}

// lookup serializes one schema from the immutable index. The resulting JSON
// can be modified by the caller without changing captured source data.
func (r *SchemaReferenceResolver) lookup(
	ctx context.Context,
	target schemaLocation,
) (*SchemaTarget, error) {
	indexed, ok := r.schemas[target]
	if !ok {
		return nil, ErrReferenceTargetNotFound
	}

	value, err := newReferenceTarget(
		ctx,
		target.document,
		indexed.scope.base,
		target.pointer,
		indexed.value,
	)
	if err != nil {
		return nil, err
	}
	return &SchemaTarget{ReferenceTarget: *value, Dialect: indexed.dialect}, nil
}

// scopeByURI accepts either a schema resource ID or a captured document alias.
// A captured document without selected schemas cannot supply a schema target.
func (r *SchemaReferenceResolver) scopeByURI(uri *url.URL) (*schemaScope, error) {
	key := documentURIKey(uri)
	if scope := r.ids[key]; scope != nil {
		return scope, nil
	}

	document := r.documents.documents[key]
	if document == nil {
		return nil, ErrReferenceDocumentNotFound
	}

	scope := r.scopes[document]
	if scope == nil {
		return nil, ErrReferenceTargetNotFound
	}

	return scope, nil
}

// targetLocation expands a resource-relative pointer to a physical location.
// Only anchors declared within this resource can match a plain name fragment.
func (s *schemaScope) targetLocation(
	ctx context.Context,
	fragment string,
) (schemaLocation, error) {
	target := s.root

	if fragment == "" {
		return target, nil
	}
	if strings.HasPrefix(fragment, "/") {
		// Reuse strict pointer traversal for escape and array index validation.
		if _, err := referencePointer(ctx, s.value, fragment); err != nil {
			return schemaLocation{}, err
		}
		target.pointer += fragment
		return target, nil
	}

	pointer, ok := s.anchors[fragment]
	if !ok {
		return schemaLocation{}, ErrReferenceTargetNotFound
	}

	target.pointer = pointer

	return target, nil
}
