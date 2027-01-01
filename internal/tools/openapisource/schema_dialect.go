package openapisource

import (
	"errors"
	"strings"
)

// JSONSchema202012Dialect is the general-purpose JSON Schema 2020-12 dialect.
const JSONSchema202012Dialect = "https://json-schema.org/draft/2020-12/schema"

const (
	openAPI31Dialect = "https://spec.openapis.org/oas/3.1/dialect/base"
	openAPI32Dialect = "https://spec.openapis.org/oas/3.2/dialect/2026-02-26"
)

// ErrUnsupportedSchemaDialect identifies a declaration outside the supported
// set of JSON Schema 2020-12 and OpenAPI dialects.
var ErrUnsupportedSchemaDialect = errors.New("unsupported OpenAPI schema dialect")

// ErrInvalidSchemaDialectLocation identifies $schema on a subschema that
// doesn't start a schema resource.
var ErrInvalidSchemaDialectLocation = errors.New("OpenAPI schema $schema requires a schema resource root")

// ParseSchemaDialect accepts supported 2020-12 dialect identifiers without
// fetching metaschemas. It retains the authored spelling for provenance.
func ParseSchemaDialect(declaration any) (string, error) {
	dialect, _ := declaration.(string)
	switch strings.TrimSuffix(dialect, "#") {
	case JSONSchema202012Dialect,
		openAPI31Dialect,
		"https://spec.openapis.org/oas/3.1/dialect/2024-10-25",
		"https://spec.openapis.org/oas/3.1/dialect/2024-11-10",
		"https://spec.openapis.org/oas/3.2/dialect/2025-09-17",
		openAPI32Dialect:
		return dialect, nil
	default:
		return "", ErrUnsupportedSchemaDialect
	}
}

// schemaDialectDefault selects the dialect for a selected root without a
// $schema declaration. The containing OpenAPI document owns any declared
// default. Standalone schemas and fragments use the entry version's built-in
// default, independently of the entry document's jsonSchemaDialect setting.
func schemaDialectDefault(location schemaLocation, entry *referenceDocument) (string, error) {
	if location.pointer != "" {
		document, _ := location.document.value.(map[string]any)
		if dialect := builtInSchemaDialect(document); dialect != "" {
			if declaration, present := document["jsonSchemaDialect"]; present {
				return ParseSchemaDialect(declaration)
			}
			return dialect, nil
		}
	}
	// A whole document selected as a schema may use OpenAPI field names in
	// its annotations. Only the entry description supplies the fallback.
	document, _ := entry.value.(map[string]any)
	if dialect := builtInSchemaDialect(document); dialect != "" {
		return dialect, nil
	}
	return JSONSchema202012Dialect, nil
}

// builtInSchemaDialect returns the published default for a modern OpenAPI
// version. OpenAPI 3.2.0 uses the 3.1 base URI, while 3.2.1 uses a dated URI.
func builtInSchemaDialect(document map[string]any) string {
	version, _ := document["openapi"].(string)
	switch {
	case version == "3.2.1":
		return openAPI32Dialect
	case version == "3.2.0", strings.HasPrefix(version, "3.1.") && supportedOpenAPIVersion.MatchString(version):
		return openAPI31Dialect
	default:
		return ""
	}
}
