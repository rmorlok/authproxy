package openapisource

import (
	"cmp"
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// ErrUnindexedSchemaScope indicates that a selected schema is beneath a
// declaration of $id or $schema. Select the enclosing schema so its base and
// dialect are available when indexing its descendants.
var ErrUnindexedSchemaScope = errors.New("select the enclosing OpenAPI schema that declares $id or $schema")

// IndexSchemas walks only the 2020-12-compatible schemas identified by roots
// and their schema-valued keywords. The caller selects Schema Object positions
// and includes the containing schema root when selecting a descendant of an
// $id or $schema. Each schema retains its effective dialect. The index never
// follows references during this walk, so recursive links require no extra
// work and examples remain opaque.
func (r *ReferenceResolver) IndexSchemas(
	ctx context.Context,
	roots []SchemaLocation,
	limits SchemaReferenceLimits,
) (*SchemaReferenceResolver, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limits.MaxSchemas <= 0 || limits.MaxIndexBytes <= 0 {
		return nil, errors.New("invalid OpenAPI schema reference limits")
	}
	if len(roots) > limits.MaxSchemas {
		return nil, ErrReferenceResolutionLimit
	}

	resolver := &SchemaReferenceResolver{
		documents: r,
		schemas:   make(map[schemaLocation]indexedSchema),
		scopes:    make(map[*referenceDocument]*schemaScope),
		ids:       make(map[string]*schemaScope),
	}
	indexer := schemaIndexer{
		resolver:  resolver,
		remaining: limits,
	}

	// Visit containing roots first so an explicitly listed descendant keeps
	// the scope it inherits through its containing schema.
	ordered := slices.Clone(roots)
	slices.SortStableFunc(ordered, func(a, b SchemaLocation) int {
		return cmp.Compare(len(a.JSONPointer), len(b.JSONPointer))
	})

	for _, root := range ordered {
		if err := indexer.addRoot(ctx, root); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return resolver, nil
}

// schemaIndexer owns the remaining budget and is discarded when indexing ends.
type schemaIndexer struct {
	resolver  *SchemaReferenceResolver
	remaining SchemaReferenceLimits
}

// addRoot proves the supplied pointer refers to a value in the captured
// document. A root already found through another root uses the indexed scope.
func (b *schemaIndexer) addRoot(ctx context.Context, root SchemaLocation) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	document, err := b.resolver.documents.documentByURI(root.DocumentURI)
	if err != nil {
		return err
	}

	location := schemaLocation{
		document: document,
		pointer:  root.JSONPointer,
	}

	if _, ok := b.resolver.schemas[location]; ok {
		return nil
	}

	if len(root.JSONPointer) > b.remaining.MaxIndexBytes {
		return ErrReferenceResolutionLimit
	}

	// The entry is an OpenAPI description. For captured documents, use the
	// selected OpenAPI section as well as the version marker to distinguish
	// descriptions from standalone schemas with an openapi annotation.
	documentRoot, _ := document.value.(map[string]any)

	section, _, _ := strings.Cut(strings.TrimPrefix(root.JSONPointer, "/"), "/")

	isOpenAPISection := document == b.resolver.documents.root ||
		section == "components" ||
		section == "paths" ||
		section == "webhooks"
	skipRootSchemaDeclaration := isOpenAPISection &&
		builtInSchemaDialect(documentRoot) != ""

	if root.JSONPointer != "" {
		version, _ := documentVersion(documentRoot)
		isSwaggerSection := isOpenAPISection ||
			section == "definitions" ||
			section == "parameters" ||
			section == "responses"

		// References into known legacy descriptions require legacy conversion.
		// A standalone schema can still use OpenAPI header names as data.
		if (version == "2.0" && isSwaggerSection) ||
			(strings.HasPrefix(version, "3.0.") && isOpenAPISection) {
			return ErrUnsupportedSchemaDialect
		}
	}

	var hasEnclosingScope bool
	value, err := walkReferencePointer(
		ctx,
		document.value,
		root.JSONPointer,
		func(ancestor any) {
			object, _ := ancestor.(map[string]any)

			// Property maps can also use these names. Schema-valued entries
			// cannot declare a base or dialect for a sibling property.
			_, hasID := object["$id"].(string)
			_, hasDialect := object["$schema"].(string)

			// An OpenAPI document's $schema can be an editor hint. Only
			// skip it at the first ancestor, which is the document root.
			hasEnclosingScope = hasEnclosingScope || hasID || (hasDialect && !skipRootSchemaDeclaration)
			skipRootSchemaDeclaration = false
		},
	)
	if err != nil {
		return err
	}

	if hasEnclosingScope {
		// Starting below a declaration could choose a different base or
		// dialect. Visit the declaring schema before selecting descendants.
		return ErrUnindexedSchemaScope
	}

	var dialect string
	object, _ := value.(map[string]any)
	if _, explicit := object["$schema"]; !explicit {
		dialect, err = schemaDialectDefault(location, b.resolver.documents.root)
		if err != nil {
			return err
		}
	}

	scope := b.resolver.scopes[document]
	if scope == nil {
		scope = &schemaScope{
			root: schemaLocation{
				document: document,
				pointer:  "",
			},
			base:  document.base,
			value: document.value,
		}
		b.resolver.scopes[document] = scope
	}

	return b.visit(ctx, location, value, scope, dialect, true)
}

// visit admits a schema node, establishes its lexical scope, and visits only
// its immediate schema children. It retains values from the immutable capture.
func (b *schemaIndexer) visit(
	ctx context.Context,
	location schemaLocation,
	value any,
	scope *schemaScope,
	dialect string,
	root bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.remaining.MaxSchemas == 0 || !b.chargeText(location.pointer) {
		return ErrReferenceResolutionLimit
	}
	b.remaining.MaxSchemas--

	object, ok := value.(map[string]any)
	if !ok {
		if _, boolean := value.(bool); !boolean {
			return ErrInvalidSchemaLocation
		}
		b.resolver.schemas[location] = indexedSchema{
			value:   value,
			scope:   scope,
			dialect: dialect,
		}
		return nil
	}

	id, declaresID := object["$id"]
	if declaration, explicit := object["$schema"]; explicit {
		if !root && !declaresID {
			return ErrInvalidSchemaDialectLocation
		}

		var err error
		dialect, err = ParseSchemaDialect(declaration)
		if err != nil {
			return err
		}
	}

	if declaresID {
		var err error
		scope, err = b.addID(location, value, scope, id)
		if err != nil {
			return err
		}
	}

	for _, keyword := range [...]string{"$anchor", "$dynamicAnchor"} {
		if anchor, ok := object[keyword]; ok {
			if err := b.addAnchor(scope, location.pointer, anchor); err != nil {
				return err
			}
		}
	}

	b.resolver.schemas[location] = indexedSchema{
		value:   value,
		scope:   scope,
		dialect: dialect,
	}

	return VisitSchemaChildren(object, func(suffix string, child any) error {
		// Admit the new path before allocating a copy of the parent pointer.
		if len(suffix) > b.remaining.MaxIndexBytes-len(location.pointer) {
			return ErrReferenceResolutionLimit
		}

		return b.visit(
			ctx,
			schemaLocation{
				document: location.document,
				pointer:  location.pointer + suffix,
			},
			child,
			scope,
			dialect,
			false,
		)
	})
}

// addID creates a schema resource under its resolved canonical identifier. A
// standalone schema root can claim its document alias because both name the
// same location. Embedded schemas cannot shadow existing document identities.
func (b *schemaIndexer) addID(
	location schemaLocation,
	value any,
	parent *schemaScope,
	declaration any,
) (*schemaScope, error) {
	id, ok := declaration.(string)
	if !ok {
		return nil, ErrInvalidSchemaIdentifier
	}

	if !b.chargeText(id) {
		return nil, ErrReferenceResolutionLimit
	}

	ref, err := parseReferenceURI(id)
	if err != nil || ref.Fragment != "" {
		return nil, ErrInvalidSchemaIdentifier
	}

	base, err := resolveDocumentURI(parent.base, ref)
	if err != nil || !base.IsAbs() {
		return nil, ErrInvalidSchemaIdentifier
	}

	key := documentURIKey(base)
	if !b.chargeText(key) {
		return nil, ErrReferenceResolutionLimit
	}

	if document := b.resolver.documents.documents[key]; document != nil &&
		(document != location.document || location.pointer != "") {
		return nil, ErrReferenceIdentityConflict
	}

	if b.resolver.ids[key] != nil {
		return nil, ErrReferenceIdentityConflict
	}

	scope := &schemaScope{
		root:  location,
		base:  base,
		value: value,
	}

	b.resolver.ids[key] = scope

	if location.pointer == "" {
		// Retrieval aliases of a standalone schema expose its canonical scope.
		b.resolver.scopes[location.document] = scope
	}

	return scope, nil
}

var schemaAnchorName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// addAnchor adds a static fragment name within this resource. Static and
// dynamic anchors share the namespace for ordinary $ref lookups.
func (b *schemaIndexer) addAnchor(
	scope *schemaScope,
	pointer string,
	declaration any,
) error {
	name, ok := declaration.(string)
	if !ok {
		return ErrInvalidSchemaAnchor
	}

	if !b.chargeText(name) {
		return ErrReferenceResolutionLimit
	}

	if !schemaAnchorName.MatchString(name) {
		return ErrInvalidSchemaAnchor
	}

	if _, exists := scope.anchors[name]; exists {
		return ErrReferenceIdentityConflict
	}

	if scope.anchors == nil {
		scope.anchors = make(map[string]string)
	}

	scope.anchors[name] = pointer

	return nil
}

// chargeText admits an indexed string without computing a potentially
// overflowing aggregate size.
func (b *schemaIndexer) chargeText(text string) bool {
	if len(text) > b.remaining.MaxIndexBytes {
		return false
	}
	b.remaining.MaxIndexBytes -= len(text)
	return true
}
