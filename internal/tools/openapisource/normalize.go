package openapisource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/rmorlok/authproxy/internal/schema/common"
)

// NormalizationVersion identifies the source document conversion rules.
const NormalizationVersion = 1

// ErrNormalizationLimit identifies source data that exceeds the caller's
// byte or traversal limits.
var ErrNormalizationLimit = errors.New("OpenAPI source normalization limit exceeded")

// NormalizationLimits bounds one capture. Input and output bytes are shared
// across the root and reference documents. Depth and values are per document.
// YAML traversal also charges expanded aliases and their scalar bytes.
type NormalizationLimits struct {
	MaxInputBytes  int
	MaxOutputBytes int
	MaxDepth       int
	MaxValues      int
}

// Normalized contains detached documents in deterministic JSON. It preserves
// retrieval and base identities for offline reference resolution. Treat this
// capture as private because its documents and addresses can contain secrets.
type Normalized struct {
	Document             common.RawJSON            `json:"document"`
	DocumentURI          string                    `json:"documentUri,omitempty"`
	BaseURI              string                    `json:"baseUri,omitempty"`
	References           map[string]common.RawJSON `json:"references,omitempty"`
	Version              string                    `json:"sourceVersion"` // The declared Swagger or OpenAPI version.
	NormalizationVersion int                       `json:"normalizationVersion"`
}

// Normalize decodes the captured root and reference documents as JSON or YAML.
// The root must be an object with a supported source version. Reference values
// stay opaque, including boolean and null schemas. The caller supplies the
// deadline. Normalization performs no I/O or reference traversal and returns
// no partial capture on failure.
func Normalize(ctx context.Context, source *Acquired, limits NormalizationLimits) (*Normalized, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, errors.New("OpenAPI source capture is required")
	}
	if limits.MaxInputBytes <= 0 || limits.MaxOutputBytes <= 0 || limits.MaxDepth <= 0 || limits.MaxValues <= 0 {
		return nil, errors.New("invalid OpenAPI source normalization limits")
	}

	// Each document debits the remaining byte allowance before the next one
	// can be decoded. The per-document traversal bounds stay the same.
	root, value, err := normalizeDocument(ctx, source.Document, limits)
	if err != nil {
		return nil, fmt.Errorf("OpenAPI root document: %w", err)
	}
	version, err := documentVersion(value)
	if err != nil {
		return nil, err
	}
	limits.MaxInputBytes -= len(source.Document)
	limits.MaxOutputBytes -= len(root)

	references := make(map[string]common.RawJSON, len(source.References))
	for index, uri := range slices.Sorted(maps.Keys(source.References)) {
		raw := source.References[uri]
		document, _, err := normalizeDocument(ctx, raw, limits)
		if err != nil {
			// A stable position identifies the failing entry without exposing
			// the retrieval URI, which may contain a credential in its query.
			return nil, fmt.Errorf("OpenAPI reference document %d: %w", index+1, err)
		}
		references[uri] = document
		limits.MaxInputBytes -= len(raw)
		limits.MaxOutputBytes -= len(document)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Normalized{
		Document:             root,
		DocumentURI:          source.DocumentURI,
		BaseURI:              source.BaseURI,
		References:           references,
		Version:              version,
		NormalizationVersion: NormalizationVersion,
	}, nil
}

// normalizeDocument bounds parsing and re-encodes one document with sorted
// object keys. JSON takes precedence over YAML so it keeps strict duplicate
// key detection and exact scalar types.
func normalizeDocument(ctx context.Context, raw []byte, limits NormalizationLimits) (common.RawJSON, any, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(raw) > limits.MaxInputBytes || limits.MaxOutputBytes == 0 {
		return nil, nil, ErrNormalizationLimit
	}
	decodeLimits := common.JSONDecodeLimits{
		MaxBytes: limits.MaxInputBytes, MaxDepth: limits.MaxDepth, MaxValues: limits.MaxValues,
	}
	var value any
	var err error
	if json.Valid(raw) {
		value, err = common.DecodeBoundedJSON(ctx, raw, decodeLimits)
	} else {
		value, err = common.DecodeBoundedYAML(ctx, raw, decodeLimits, limits.MaxOutputBytes)
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, nil, contextErr
	}
	if errors.Is(err, common.ErrJSONDecodeLimit) {
		return nil, nil, ErrNormalizationLimit
	}
	if err != nil {
		return nil, nil, errors.New("invalid JSON or YAML document")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, nil, errors.New("document cannot be represented as JSON")
	}
	if len(encoded) > limits.MaxOutputBytes {
		return nil, nil, ErrNormalizationLimit
	}
	return common.RawJSON(encoded), value, nil
}

// supportedOpenAPIVersion admits the designed version families and the tested
// OpenAPI 3.2 patch range. The decimal grammar avoids overflow and coercion.
var supportedOpenAPIVersion = regexp.MustCompile(`^(3\.[01]\.(0|[1-9][0-9]*)|3\.2\.[01])$`)

// documentVersion requires one version marker and preserves its exact string.
// Error text omits the authored value because it is untrusted source content.
func documentVersion(value any) (string, error) {
	object, ok := value.(map[string]any)
	if !ok {
		return "", errors.New("OpenAPI root document must be an object")
	}
	swagger, hasSwagger := object["swagger"]
	openapi, hasOpenAPI := object["openapi"]
	if hasSwagger == hasOpenAPI {
		return "", errors.New("OpenAPI root document must declare exactly one of swagger or openapi")
	}
	if hasSwagger {
		if version, ok := swagger.(string); ok && version == "2.0" {
			return version, nil
		}
		return "", errors.New("unsupported Swagger source version")
	}
	if version, ok := openapi.(string); ok && supportedOpenAPIVersion.MatchString(version) {
		return version, nil
	}
	return "", errors.New("unsupported OpenAPI source version")
}
