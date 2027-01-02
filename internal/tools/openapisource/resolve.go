package openapisource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/rmorlok/authproxy/internal/schema/common"
)

// ErrReferenceResolutionLimit identifies a capture exceeding a resolver limit.
var ErrReferenceResolutionLimit = errors.New("OpenAPI reference resolution limit exceeded")

// ErrReferenceIdentityConflict indicates competing documents, schema resource
// IDs, or anchors claim the same reference identity.
var ErrReferenceIdentityConflict = errors.New("OpenAPI reference identity conflict")

// ErrReferenceDocumentNotFound indicates a URI absent from the capture.
var ErrReferenceDocumentNotFound = errors.New("OpenAPI reference document was not captured")

// ReferenceLimits bounds the private index built from a normalized capture.
type ReferenceLimits struct {
	MaxDocuments int                     // Includes the entry document.
	JSON         common.JSONDecodeLimits // Bytes across the capture, depth and values per document.
}

// ReferenceResolver indexes decoded source documents by URI. Once built, it
// is read-only and supports concurrent lookups without network or file access.
type ReferenceResolver struct {
	root      *referenceDocument
	documents map[string]*referenceDocument // Canonical URI aliases for the captured documents.
}

// referenceDocument retains the retrieval identity alongside the effective
// base that applies to references within this document.
type referenceDocument struct {
	uri   string
	base  *url.URL
	value any
}

// ReferenceTarget is one location in the capture. The value owns its JSON
// bytes and may be a scalar or null. URIs and values can contain private data.
type ReferenceTarget struct {
	DocumentURI string // Authored retrieval URI, empty for an inline entry document.
	BaseURI     string // Effective base at the target, including any OpenAPI $self or schema $id.
	JSONPointer string // Decoded RFC 6901 pointer. Empty means the document root.
	Value       common.RawJSON
}

// NewReferenceResolver decodes and indexes the normalized capture once. It
// records retrieval and configured base aliases, and honors the $self base of
// OpenAPI 3.2 documents. No references are followed while building the index.
// Input documents and the reference map must remain stable until it returns.
func NewReferenceResolver(
	ctx context.Context,
	source *Normalized,
	limits ReferenceLimits,
) (*ReferenceResolver, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, errors.New("normalized OpenAPI source is required")
	}
	if limits.MaxDocuments <= 0 ||
		limits.JSON.MaxBytes <= 0 ||
		limits.JSON.MaxDepth <= 0 ||
		limits.JSON.MaxValues <= 0 {
		return nil, errors.New("invalid OpenAPI reference resolution limits")
	}
	if len(source.References) >= limits.MaxDocuments {
		return nil, ErrReferenceResolutionLimit
	}

	resolver := &ReferenceResolver{
		documents: make(map[string]*referenceDocument, len(source.References)+1),
	}
	root, err := resolver.indexDocument(
		ctx,
		source.Document,
		source.DocumentURI,
		source.BaseURI,
		limits.JSON,
	)
	if err != nil {
		return nil, fmt.Errorf("OpenAPI root document: %w", err)
	}
	resolver.root = root
	limits.JSON.MaxBytes -= len(source.Document)

	// Use stable positions in errors so private URI queries are never printed.
	for i, uri := range slices.Sorted(maps.Keys(source.References)) {
		if uri == "" {
			return nil, fmt.Errorf("OpenAPI reference document %d: %w", i+1, ErrInvalidReferenceURI)
		}
		raw := source.References[uri]
		if _, err := resolver.indexDocument(ctx, raw, uri, "", limits.JSON); err != nil {
			return nil, fmt.Errorf("OpenAPI reference document %d: %w", i+1, err)
		}
		limits.JSON.MaxBytes -= len(raw)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return resolver, nil
}

// Resolve looks up one URI reference and optional JSON Pointer in the index.
// An empty referringDocumentURI selects the entry document. For a reference
// inside a target, pass its DocumentURI to use that document's own base. The
// result preserves any references in the target, so recursive schemas stay
// finite. Schema-scoped identifiers and anchors belong to schema compilation.
func (r *ReferenceResolver) Resolve(
	ctx context.Context,
	referringDocumentURI, reference string,
) (*ReferenceTarget, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	from, err := r.documentByURI(referringDocumentURI)
	if err != nil {
		return nil, err
	}

	ref, err := parseReferenceURI(reference)
	if err != nil {
		return nil, err
	}

	resolved, err := resolveDocumentURI(from.base, ref)
	if err != nil {
		return nil, err
	}

	document := from // Fragment-only references also work for an inline source with no base URI.
	if resolved.IsAbs() {
		document = r.documents[documentURIKey(resolved)]
		if document == nil {
			return nil, ErrReferenceDocumentNotFound
		}
	}

	value, err := referencePointer(ctx, document.value, resolved.Fragment)
	if err != nil {
		return nil, err
	}

	return newReferenceTarget(ctx, document, document.base, resolved.Fragment, value)
}

// OpenAPIVersion returns the version declared by a captured document. A
// standalone schema or fragment without a document header returns an empty
// version so callers can apply the context in which it was referenced. A
// standalone legacy Reference Object's siblings cannot declare a version.
func (r *ReferenceResolver) OpenAPIVersion(documentURI string) (string, error) {
	document, err := r.documentByURI(documentURI)
	if err != nil {
		return "", err
	}
	object, _ := document.value.(map[string]any)
	if _, reference := object["$ref"]; reference && document != r.root {
		return "", nil
	}
	_, swagger := object["swagger"]
	_, openapi := object["openapi"]
	if !swagger && !openapi {
		return "", nil
	}
	return documentVersion(object)
}

// documentByURI finds a captured document by any of its URI aliases. The
// empty URI selects the entry document, including when it was fetched.
func (r *ReferenceResolver) documentByURI(raw string) (*referenceDocument, error) {
	if raw == "" {
		return r.root, nil
	}
	uri, err := parseDocumentURI(raw)
	if err != nil {
		return nil, err
	}
	document := r.documents[documentURIKey(uri)]
	if document == nil {
		return nil, ErrReferenceDocumentNotFound
	}
	return document, nil
}

// newReferenceTarget encodes a selected value without exposing the index's
// internal tree or any private value in an encoding error.
func newReferenceTarget(
	ctx context.Context,
	document *referenceDocument,
	base *url.URL,
	pointer string,
	value any,
) (*ReferenceTarget, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("OpenAPI reference target could not be encoded as JSON")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	target := &ReferenceTarget{
		DocumentURI: document.uri,
		JSONPointer: pointer,
		Value:       common.RawJSON(raw),
	}

	if base != nil {
		target.BaseURI = base.String()
	}

	return target, nil
}

// indexDocument registers the decoded document under each of its identities.
// Aliases for the same document are allowed. Competing documents are rejected
// before any reference can resolve to an ambiguous value.
func (r *ReferenceResolver) indexDocument(
	ctx context.Context,
	raw common.RawJSON,
	uri, base string,
	limits common.JSONDecodeLimits,
) (*referenceDocument, error) {
	value, err := common.DecodeBoundedJSON(ctx, raw, limits)
	if errors.Is(err, common.ErrJSONDecodeLimit) {
		return nil, ErrReferenceResolutionLimit
	}
	if err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, contextErr
		}
		return nil, errors.New("invalid normalized OpenAPI document")
	}

	var retrieval, effective *url.URL
	if uri != "" {
		retrieval, err = parseDocumentURI(uri)
		if err != nil {
			return nil, err
		}
		effective = retrieval
	}

	if base != "" {
		effective, err = parseDocumentURI(base)
		if err != nil {
			return nil, err
		}
	}

	self, err := openAPISelfURI(value, effective)
	if err != nil {
		return nil, err
	}

	document := &referenceDocument{
		uri:   uri,
		base:  effective,
		value: value,
	}
	if self != nil {
		document.base = self
	}

	for _, alias := range []*url.URL{retrieval, effective, self} {
		if alias == nil {
			continue
		}

		key := documentURIKey(alias)
		if existing := r.documents[key]; existing != nil && existing != document {
			return nil, ErrReferenceIdentityConflict
		}

		r.documents[key] = document
	}

	return document, nil
}

// parseDocumentURI accepts an absolute identity without a fragment. A URI
// reference with a fragment identifies a location, not a captured document.
func parseDocumentURI(raw string) (*url.URL, error) {
	uri, err := parseReferenceURI(raw)
	if err != nil || !uri.IsAbs() || strings.Contains(raw, "#") {
		return nil, ErrInvalidReferenceURI
	}
	return uri, nil
}

// openAPISelfURI interprets $self on OpenAPI 3.2 documents. A relative $self
// uses the configured or retrieval base before becoming the document's base.
func openAPISelfURI(value any, base *url.URL) (*url.URL, error) {
	object, _ := value.(map[string]any)
	version, _ := object["openapi"].(string)
	self, present := object["$self"]

	if !present ||
		!strings.HasPrefix(version, "3.2.") ||
		!supportedOpenAPIVersion.MatchString(version) {
		return nil, nil
	}

	invalid := fmt.Errorf("invalid OpenAPI $self: %w", ErrInvalidReferenceURI)

	text, ok := self.(string)
	if !ok {
		return nil, invalid
	}

	ref, err := parseReferenceURI(text)
	if err != nil {
		return nil, invalid
	}

	resolved, err := resolveDocumentURI(base, ref)
	if err != nil || !resolved.IsAbs() {
		return nil, invalid
	}

	// A base URI identifies the document independent of any fragment.
	resolved.Fragment, resolved.RawFragment = "", ""

	return resolved, nil
}
