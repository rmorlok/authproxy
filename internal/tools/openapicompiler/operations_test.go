package openapicompiler

import (
	"context"
	"strings"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
	"github.com/stretchr/testify/require"
)

// operationReferenceLimitsForTest accommodates the small operation fixtures.
func operationReferenceLimitsForTest() openapisource.ReferenceLimits {
	return openapisource.ReferenceLimits{
		MaxDocuments: 5,
		JSON:         common.JSONDecodeLimits{MaxBytes: 16384, MaxDepth: 32, MaxValues: 512},
	}
}

// normalizeOperationsForTest prepares the same capture the compiler receives
// from a refresh, including its retrieval and reference identities.
func normalizeOperationsForTest(t *testing.T, acquired openapisource.Acquired) *openapisource.Normalized {
	t.Helper()
	source, err := openapisource.Normalize(t.Context(), &acquired, openapisource.NormalizationLimits{
		MaxInputBytes: 16384, MaxOutputBytes: 16384, MaxDepth: 32, MaxValues: 512,
	})
	require.NoError(t, err)
	return source
}

// TestDiscoverOperationsVersions verifies fixed operation fields for each
// supported version family and the additional method fields introduced in 3.2.
func TestDiscoverOperationsVersions(t *testing.T) {
	const commonPath = `"/things":{
		"put":{"operationId":"putThing","responses":{"200":{"description":"OK"}}},
		"patch":{"operationId":"patchThing","responses":{"200":{"description":"OK"}}},
		"post":{"operationId":"createThing","responses":{"200":{"description":"OK"}}},
		"options":{"operationId":"optionsThing","responses":{"200":{"description":"OK"}}},
		"head":{"operationId":"headThing","responses":{"200":{"description":"OK"}}},
		"delete":{"operationId":"deleteThing","responses":{"200":{"description":"OK"}}},
		"get":{"operationId":"getThings","responses":{"200":{"description":"OK"}}}`
	const traceOperation = `,"trace":{"operationId":"traceThing","responses":{"200":{"description":"OK"}}}`
	const queryOperations = `,"query":{"operationId":"queryThings","responses":{"200":{"description":"OK"}}},
		"additionalOperations":{
			"Custom":{"operationId":"mixedCase","responses":{"200":{"description":"OK"}}},
			"CUSTOM":{"operationId":"upperCase","responses":{"200":{"description":"OK"}}}
		}`
	for _, tc := range []struct {
		name       string
		version    string
		operations string
		methods    []string
	}{
		{"Swagger 2.0", `"swagger":"2.0"`, "", []string{"DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT"}},
		{"OpenAPI 3.0", `"openapi":"3.0.4"`, traceOperation, []string{"DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT", "TRACE"}},
		{"OpenAPI 3.1", `"openapi":"3.1.2"`, traceOperation, []string{"DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT", "TRACE"}},
		{"OpenAPI 3.2.0", `"openapi":"3.2.0"`, traceOperation + queryOperations, []string{"CUSTOM", "Custom", "DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT", "QUERY", "TRACE"}},
		{"OpenAPI 3.2.1", `"openapi":"3.2.1"`, traceOperation + queryOperations, []string{"CUSTOM", "Custom", "DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT", "QUERY", "TRACE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := normalizeOperationsForTest(t, openapisource.Acquired{Document: []byte(`{` + tc.version + `,
				"info":{"title":"Things","version":"1.0"},"paths":{` + commonPath + tc.operations + `}}}`)})

			// Normalize fixed fields to wire methods and preserve the case of
			// each explicit method in additionalOperations.
			operations, err := DiscoverOperations(t.Context(), source, operationReferenceLimitsForTest())
			require.NoError(t, err)
			methods := make([]string, 0, len(operations))
			for _, operation := range operations {
				methods = append(methods, operation.Method)
				require.Equal(t, "/things", operation.Path)
			}
			require.ElementsMatch(t, tc.methods, methods)
		})
	}
}

// TestDiscoverOperationsPreservesLocations checks ordering, exact paths, and
// the physical operation and Path Item locations used by later compiler stages.
func TestDiscoverOperationsPreservesLocations(t *testing.T) {
	const retrievalURI = "https://provider.example/download?revision=4"
	const configuredBase = "https://provider.example/spec/root.yaml"
	const effectiveBase = "https://provider.example/spec/v1/openapi.yaml"
	const path = "/a/{itemId}/~detail"
	const pathPointer = "/paths/~1a~1{itemId}~1~0detail"
	source := normalizeOperationsForTest(t, openapisource.Acquired{
		DocumentURI: retrievalURI,
		BaseURI:     configuredBase,
		Document: []byte(`{"openapi":"3.2.1","$self":"v1/openapi.yaml","info":{"title":"Things","version":"1.0"},
			"paths":{
				"/z":{"get":{"responses":{"200":{"description":"OK"}}}},
				"x-not-a-path":{"get":{"operationId":"extension"}},
				"/a/{itemId}/~detail":{
					"post":{"operationId":" CreateThing ","responses":{"201":{"description":"Created"}}},
					"parameters":[{"name":"itemId","in":"path","required":true,"schema":{"type":"string"}}],
					"additionalOperations":{"custom~method":{"operationId":"customThing","responses":{"200":{"description":"OK"}}}},
					"get":{"operationId":"getThing","responses":{"200":{"description":"OK"}}}
				}
			},
			"webhooks":{"incoming":{"post":{"operationId":"webhook","responses":{"200":{"description":"OK"}}}}},
			"components":{
				"pathItems":{"Example":{"get":{"operationId":"unusedPathItem","responses":{"200":{"description":"OK"}}}}},
				"callbacks":{"Callback":{"{$request.body#/url}":{"post":{"operationId":"callback","responses":{"200":{"description":"OK"}}}}}}
			}
		}`),
	})

	// Discover outbound operations in stable order and keep their exact
	// authored names. An operation without an explicit ID is still present.
	operations, err := DiscoverOperations(t.Context(), source, operationReferenceLimitsForTest())
	require.NoError(t, err)
	require.Len(t, operations, 4)
	for i, want := range []struct {
		path, method, id, pointer string
	}{
		{path, "GET", "getThing", pathPointer + "/get"},
		{path, "POST", " CreateThing ", pathPointer + "/post"},
		{path, "custom~method", "customThing", pathPointer + "/additionalOperations/custom~0method"},
		{"/z", "GET", "", "/paths/~1z/get"},
	} {
		operation := operations[i]
		require.Equal(t, want.path, operation.Path)
		require.Equal(t, want.method, operation.Method)
		require.Equal(t, want.id, operation.OperationID)
		require.Equal(t, want.pointer, operation.Location.JSONPointer)
		require.Equal(t, retrievalURI, operation.Location.DocumentURI)
		require.Equal(t, effectiveBase, operation.Location.BaseURI)
	}

	// Later stages can read the raw operation and the inherited parameters
	// from their original locations without replaying operation discovery.
	require.JSONEq(t, `{"operationId":"getThing","responses":{"200":{"description":"OK"}}}`, string(operations[0].Location.Value))
	require.Equal(t, pathPointer, operations[0].PathItem.JSONPointer)
	require.Equal(t, retrievalURI, operations[0].PathItem.DocumentURI)
	require.Equal(t, effectiveBase, operations[0].PathItem.BaseURI)
	require.Contains(t, string(operations[0].PathItem.Value), `"parameters"`)
	for range 4 {
		repeated, err := DiscoverOperations(t.Context(), source, operationReferenceLimitsForTest())
		require.NoError(t, err)
		require.Equal(t, operations, repeated)
	}
}

// TestDiscoverOperationsReferencedPathItem verifies that the addressed API path
// stays distinct from the location and base of an offline Path Item target.
func TestDiscoverOperationsReferencedPathItem(t *testing.T) {
	const externalURI = "https://provider.example/api/items/models.json"
	const externalBase = "https://provider.example/api/models/index.json"
	source := normalizeOperationsForTest(t, openapisource.Acquired{
		DocumentURI: "https://provider.example/download/openapi.json",
		BaseURI:     "https://provider.example/api/index.json",
		Document: []byte(`{"openapi":"3.2.1","paths":{
			"/users":{"$ref":"items/models.json#/x-item"}
		}}`),
		References: map[string][]byte{
			externalURI: []byte(`{"openapi":"3.2.1","$self":"../models/index.json","x-item":{
				"get":{"operationId":"listUsers","responses":{"200":{"description":"OK"}}},
				"parameters":[{"$ref":"parameters.json#/search"}]
			}}`),
		},
	})

	// Resolve the supplied Path Item offline without following its parameter
	// reference, which is handled by the later parameter compiler.
	operations, err := DiscoverOperations(t.Context(), source, operationReferenceLimitsForTest())
	require.NoError(t, err)
	require.Len(t, operations, 1)
	operation := operations[0]
	require.Equal(t, "/users", operation.Path)
	require.Equal(t, "GET", operation.Method)
	require.Equal(t, "listUsers", operation.OperationID)
	require.Equal(t, externalURI, operation.Location.DocumentURI)
	require.Equal(t, externalBase, operation.Location.BaseURI)
	require.Equal(t, "/x-item/get", operation.Location.JSONPointer)
	require.Equal(t, externalURI, operation.PathItem.DocumentURI)
	require.Equal(t, externalBase, operation.PathItem.BaseURI)
	require.Equal(t, "/x-item", operation.PathItem.JSONPointer)
	require.Contains(t, string(operation.PathItem.Value), `"$ref":"parameters.json#/search"`)
}

// TestDiscoverOperationsPathsByVersion verifies when omission of the Paths
// Object is permitted and rejects method fields outside their defined versions.
func TestDiscoverOperationsPathsByVersion(t *testing.T) {
	for _, tc := range []struct {
		name, document string
		reject         bool
	}{
		{"Swagger requires paths", `{"swagger":"2.0"}`, true},
		{"OpenAPI 3.0 requires paths", `{"openapi":"3.0.4"}`, true},
		{"OpenAPI 3.1 webhook without paths", `{"openapi":"3.1.2","webhooks":{"incoming":{"post":{}}}}`, false},
		{"OpenAPI 3.2 without paths", `{"openapi":"3.2.1"}`, false},
		{"OpenAPI 3.2 with empty paths", `{"openapi":"3.2.1","paths":{}}`, false},
		{"TRACE in Swagger", `{"swagger":"2.0","paths":{"/things":{"trace":{}}}}`, true},
		{"QUERY before 3.2", `{"openapi":"3.1.2","paths":{"/things":{"query":{}}}}`, true},
		{"additional operations before 3.2", `{"openapi":"3.0.4","paths":{"/things":{"additionalOperations":{"COPY":{}}}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := normalizeOperationsForTest(t, openapisource.Acquired{Document: []byte(tc.document)})
			operations, err := DiscoverOperations(t.Context(), source, operationReferenceLimitsForTest())
			if tc.reject {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, operations)
		})
	}
}

// TestDiscoverOperationsRejectsMalformedInput exercises invalid structures
// after decoding but before an operation is selected for compilation.
func TestDiscoverOperationsRejectsMalformedInput(t *testing.T) {
	for _, tc := range []struct {
		name, paths string
	}{
		{"paths is a scalar", `"private-data"`},
		{"path lacks a leading slash", `{"private-data":{"get":{}}}`},
		{"path item is null", `{"/private-data":null}`},
		{"path item reference is unavailable", `{"/private-data":{"$ref":"https://example.test/other.json?key=private-data"}}`},
		{"path item reference cycle", `{"/private-data":{"$ref":"#/paths/~1private-data"}}`},
		{"path item reference has unsupported siblings", `{"/private-data":{"$ref":"#/paths/~1other","get":{}},"/other":{"post":{}}}`},
		{"operation is a scalar", `{"/private-data":{"get":"private-data"}}`},
		{"operation ID is not a string", `{"/private-data":{"get":{"operationId":["private-data"]}}}`},
		{"operation ID is blank", `{"/private-data":{"get":{"operationId":"  "}}}`},
		{"operation ID is duplicated", `{"/a":{"get":{"operationId":"private-data"}},"/z":{"post":{"operationId":"private-data"}}}`},
		{"additional operations is a scalar", `{"/private-data":{"additionalOperations":"private-data"}}`},
		{"additional method is not a token", `{"/private-data":{"additionalOperations":{"private-data?":{}}}}`},
		{"additional method is a fixed method", `{"/private-data":{"additionalOperations":{"POST":{}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := normalizeOperationsForTest(t, openapisource.Acquired{
				DocumentURI: "https://provider.example/openapi.json?token=private-data",
				Document:    []byte(`{"openapi":"3.2.1","paths":` + tc.paths + `}`),
			})

			// Invalid authored data may include credentials and cannot appear
			// in an error that might become a public import diagnostic.
			operations, err := DiscoverOperations(t.Context(), source, operationReferenceLimitsForTest())
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private-data")
			require.Empty(t, operations)
		})
	}
}

// TestDiscoverOperationsHonorsLimits prevents bypassing the resolver budget
// and cancellation checks when discovery receives a normalized capture.
func TestDiscoverOperationsHonorsLimits(t *testing.T) {
	source := normalizeOperationsForTest(t, openapisource.Acquired{
		Document: []byte(`{"openapi":"3.2.1","paths":{"/things":{"get":{}}}}`),
	})

	// Discovery fails once the reference budget cannot index the capture.
	limits := operationReferenceLimitsForTest()
	limits.JSON.MaxBytes = len(source.Document) - 1
	operations, err := DiscoverOperations(t.Context(), source, limits)
	require.ErrorIs(t, err, openapisource.ErrReferenceResolutionLimit)
	require.Empty(t, operations)

	// A captured Path Item can be reused under several routes. The capture
	// fits, but reading the same target twice exhausts the expansion budget.
	shared := normalizeOperationsForTest(t, openapisource.Acquired{Document: []byte(`{"openapi":"3.2.1",
		"paths":{"/a":{"$ref":"#/components/pathItems/Shared"},"/b":{"$ref":"#/components/pathItems/Shared"}},
		"components":{"pathItems":{"Shared":{"description":"` + strings.Repeat("a", 512) + `","get":{}}}}
	}`)})
	limits.JSON.MaxBytes = len(shared.Document)
	operations, err = DiscoverOperations(t.Context(), shared, limits)
	require.ErrorIs(t, err, openapisource.ErrReferenceResolutionLimit)
	require.Empty(t, operations)
	operations, err = DiscoverOperations(t.Context(), shared, operationReferenceLimitsForTest())
	require.NoError(t, err)
	require.Len(t, operations, 2)
	require.Equal(t, "/a", operations[0].Path)
	require.Equal(t, "/b", operations[1].Path)

	// A canceled caller receives its context error without any operations.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	operations, err = DiscoverOperations(ctx, source, operationReferenceLimitsForTest())
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, operations)
}

// TestDiscoverOperationsBoundsOperationPointers checks that one Path Item's
// operations share the byte budget for their individual source pointers.
func TestDiscoverOperationsBoundsOperationPointers(t *testing.T) {
	path := "/" + strings.Repeat("a", 96)
	const pathItem = `{"additionalOperations":{"COPY":{},"LINK":{},"PURGE":{},"UNLINK":{}}}`
	source := normalizeOperationsForTest(t, openapisource.Acquired{
		Document: []byte(`{"openapi":"3.2.1","paths":{"` + path + `":` + pathItem + `}}`),
	})

	// The capture and the first operation fit, but copying the full pointer for
	// every operation exceeds the budget. Discovery must return no partial results.
	limits := operationReferenceLimitsForTest()
	limits.JSON.MaxBytes = len(source.Document) + 2*len(path)
	operations, err := DiscoverOperations(t.Context(), source, limits)
	require.ErrorIs(t, err, openapisource.ErrReferenceResolutionLimit)
	require.Empty(t, operations)

	// With room for the pointers, all four operations retain their path.
	operations, err = DiscoverOperations(t.Context(), source, operationReferenceLimitsForTest())
	require.NoError(t, err)
	require.Len(t, operations, 4)
	for _, operation := range operations {
		require.Equal(t, path, operation.Path)
	}
}
