package openapicompiler

import (
	"context"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

const selectionFallbackLimitForTest = 4096

// TestSelectOperationsFilters checks exact IDs, omission, exclusion precedence,
// and selection in the discovery order.
func TestSelectOperationsFilters(t *testing.T) {
	const exactPath = "/a/{ItemID}/%2F//./"
	source := normalizeOperationsForTest(t, openapisource.Acquired{Document: []byte(`{
		"openapi":"3.2.1",
		"paths":{
			"/z":{"post":{"operationId":"save"}},
			"` + exactPath + `":{"get":{"operationId":" List "},"additionalOperations":{"custom~Method":{}}},
			"/b":{"get":{"operationId":"list"}}
		}
	}`)})
	operations, err := DiscoverOperations(t.Context(), source, operationReferenceLimitsForTest())
	require.NoError(t, err)
	require.Len(t, operations, 4)

	// Omitted includes select all operations, even those without an authored ID.
	selected, err := SelectOperations(t.Context(), operations, nil, nil, selectionFallbackLimitForTest)
	require.NoError(t, err)
	require.Equal(t, []SelectedOperation{
		{Operation: operations[0], SourceKey: " List "},
		{Operation: operations[1], SourceKey: "custom~Method " + exactPath},
		{Operation: operations[2], SourceKey: "list"},
		{Operation: operations[3], SourceKey: "save"},
	}, selected)

	// Include list ordering never rearranges the discovered inventory, and
	// exclusions remove even an explicitly included operation.
	filter := &toolsets.OpenAPIOperationFilter{
		IncludeOperationIDs: util.ToPtr([]string{"save", "list", " List "}),
		ExcludeOperationIDs: util.ToPtr([]string{"list"}),
	}
	selected, err = SelectOperations(t.Context(), operations, filter, nil, selectionFallbackLimitForTest)
	require.NoError(t, err)
	require.Equal(t, []SelectedOperation{
		{Operation: operations[0], SourceKey: " List "},
		{Operation: operations[3], SourceKey: "save"},
	}, selected)

	// An exclusion by itself leaves unnamed operations eligible.
	filter.IncludeOperationIDs = nil
	selected, err = SelectOperations(t.Context(), operations, filter, nil, selectionFallbackLimitForTest)
	require.NoError(t, err)
	require.Equal(t, []SelectedOperation{
		{Operation: operations[0], SourceKey: " List "},
		{Operation: operations[1], SourceKey: "custom~Method " + exactPath},
		{Operation: operations[3], SourceKey: "save"},
	}, selected)

	// An explicit empty exclude list is valid.
	filter.ExcludeOperationIDs = util.ToPtr([]string{})
	selected, err = SelectOperations(t.Context(), operations, filter, nil, selectionFallbackLimitForTest)
	require.NoError(t, err)
	require.Len(t, selected, len(operations))

	// The same valid ID can appear in both lists, leaving an empty selection.
	filter.IncludeOperationIDs = util.ToPtr([]string{"save"})
	filter.ExcludeOperationIDs = util.ToPtr([]string{"save"})
	selected, err = SelectOperations(t.Context(), operations, filter, nil, selectionFallbackLimitForTest)
	require.NoError(t, err)
	require.Empty(t, selected)
}

// TestSelectOperationsOverridePreservesIdentity verifies that a provider rename
// changes the ID used for filters while the override keeps the generated key.
func TestSelectOperationsOverridePreservesIdentity(t *testing.T) {
	oldCatalog := []Operation{{Method: "GET", Path: "/calendars", OperationID: "listCalendars"}}
	oldFilter := &toolsets.OpenAPIOperationFilter{IncludeOperationIDs: util.ToPtr([]string{"listCalendars"})}
	oldSelection, err := SelectOperations(t.Context(), oldCatalog, oldFilter, nil, selectionFallbackLimitForTest)
	require.NoError(t, err)
	require.Len(t, oldSelection, 1)

	// The new catalog includes an unnamed custom operation with its own
	// override. The old filter fails because both overrides affect only keys.
	newCatalog := []Operation{
		{Method: "GET", Path: "/calendars", OperationID: "listCalendarsV2"},
		{Method: "Custom", Path: "/calendars/{ID}"},
	}
	overrides := []toolsets.OpenAPISourceKeyOverride{
		{Method: "GET", Path: "/calendars", SourceKey: "listCalendars"},
		{Method: "Custom", Path: "/calendars/{ID}", SourceKey: " customCalendar "},
	}
	selected, err := SelectOperations(t.Context(), newCatalog, oldFilter, overrides, selectionFallbackLimitForTest)
	require.Error(t, err)
	require.Empty(t, selected)

	// The new provider ID selects the renamed operation under its old key. An
	// override on an unnamed operation cannot add it to an explicit inclusion.
	newFilter := &toolsets.OpenAPIOperationFilter{IncludeOperationIDs: util.ToPtr([]string{"listCalendarsV2"})}
	selected, err = SelectOperations(t.Context(), newCatalog, newFilter, overrides, selectionFallbackLimitForTest)
	require.NoError(t, err)
	require.Equal(t, []SelectedOperation{{Operation: newCatalog[0], SourceKey: oldSelection[0].SourceKey}}, selected)

	// With unrestricted selection the unnamed operation uses its exact override.
	selected, err = SelectOperations(t.Context(), newCatalog, nil, overrides, selectionFallbackLimitForTest)
	require.NoError(t, err)
	require.Equal(t, []SelectedOperation{
		{Operation: newCatalog[0], SourceKey: "listCalendars"},
		{Operation: newCatalog[1], SourceKey: " customCalendar "},
	}, selected)
}

// TestSelectOperationsOverridesUseEntryPaths verifies that overrides match
// entry paths after reference resolution and can swap two authored identities.
func TestSelectOperationsOverridesUseEntryPaths(t *testing.T) {
	source := normalizeOperationsForTest(t, openapisource.Acquired{Document: []byte(`{
		"openapi":"3.1.0",
		"paths":{
			"/first":{"$ref":"#/components/pathItems/Referenced"},
			"/second":{"get":{"operationId":"second"}}
		},
		"components":{"pathItems":{"Referenced":{"get":{"operationId":"first"}}}}
	}`)})
	operations, err := DiscoverOperations(t.Context(), source, operationReferenceLimitsForTest())
	require.NoError(t, err)
	require.Len(t, operations, 2)
	require.Equal(t, "/components/pathItems/Referenced", operations[0].PathItem.JSONPointer)

	// The resolved pointer does not identify an entry-document operation.
	overrides := []toolsets.OpenAPISourceKeyOverride{
		{Method: "GET", Path: operations[0].PathItem.JSONPointer, SourceKey: "second"},
		{Method: "GET", Path: "/second", SourceKey: "first"},
	}
	selected, err := SelectOperations(t.Context(), operations, nil, overrides, selectionFallbackLimitForTest)
	require.Error(t, err)
	require.Empty(t, selected)

	// Both entry paths match, and only the swapped final keys are compared.
	overrides[0].Path = "/first"
	selected, err = SelectOperations(t.Context(), operations, nil, overrides, selectionFallbackLimitForTest)
	require.NoError(t, err)
	require.Equal(t, []SelectedOperation{
		{Operation: operations[0], SourceKey: "second"},
		{Operation: operations[1], SourceKey: "first"},
	}, selected)
}

// TestSelectOperationsRejectsInvalidSelection verifies that invalid authored
// configuration fails as a unit and diagnostic text omits source data.
func TestSelectOperationsRejectsInvalidSelection(t *testing.T) {
	const privatePath = "/private-data/{itemID}"
	const privateID = "private-data-ID"
	const fallback = "Copy " + privatePath
	operations := []Operation{
		{Method: "Copy", Path: privatePath},
		{Method: "GET", Path: privatePath, OperationID: privateID},
	}
	var nilSlice []string
	for _, tc := range []struct {
		name      string
		filter    *toolsets.OpenAPIOperationFilter
		overrides []toolsets.OpenAPISourceKeyOverride
	}{
		{name: "unknown included ID", filter: &toolsets.OpenAPIOperationFilter{IncludeOperationIDs: util.ToPtr([]string{"private-data-missing"})}},
		{name: "unknown excluded ID", filter: &toolsets.OpenAPIOperationFilter{ExcludeOperationIDs: util.ToPtr([]string{"private-data-missing"})}},
		{name: "ID matching is case sensitive", filter: &toolsets.OpenAPIOperationFilter{IncludeOperationIDs: util.ToPtr([]string{"private-data-id"})}},
		{name: "fallback is not a document ID", filter: &toolsets.OpenAPIOperationFilter{IncludeOperationIDs: util.ToPtr([]string{fallback})}},
		{name: "empty include", filter: &toolsets.OpenAPIOperationFilter{IncludeOperationIDs: util.ToPtr([]string{})}},
		{name: "explicit null exclude", filter: &toolsets.OpenAPIOperationFilter{ExcludeOperationIDs: &nilSlice}},
		{name: "duplicate ID in one filter", filter: &toolsets.OpenAPIOperationFilter{IncludeOperationIDs: util.ToPtr([]string{privateID, privateID})}},
		{name: "override method matching is case sensitive", overrides: []toolsets.OpenAPISourceKeyOverride{{Method: "COPY", Path: privatePath, SourceKey: "private-data-key"}}},
		{name: "override path matching preserves template names", overrides: []toolsets.OpenAPISourceKeyOverride{{Method: "Copy", Path: "/private-data/{id}", SourceKey: "private-data-key"}}},
		{name: "override path matching preserves escapes", overrides: []toolsets.OpenAPISourceKeyOverride{{Method: "Copy", Path: "/private%2Ddata/{itemID}", SourceKey: "private-data-key"}}},
		{name: "override key must be nonblank", overrides: []toolsets.OpenAPISourceKeyOverride{{Method: "Copy", Path: privatePath, SourceKey: " "}}},
		{name: "duplicate override target", overrides: []toolsets.OpenAPISourceKeyOverride{
			{Method: "Copy", Path: privatePath, SourceKey: "private-data-one"},
			{Method: "Copy", Path: privatePath, SourceKey: "private-data-two"},
		}},
		{name: "duplicate override key", overrides: []toolsets.OpenAPISourceKeyOverride{
			{Method: "Copy", Path: privatePath, SourceKey: "private-data-key"},
			{Method: "GET", Path: privatePath, SourceKey: "private-data-key"},
		}},
		{name: "override collides with a fallback", overrides: []toolsets.OpenAPISourceKeyOverride{{Method: "GET", Path: privatePath, SourceKey: fallback}}},
		{
			name:      "excluded identity still participates in collision checks",
			filter:    &toolsets.OpenAPIOperationFilter{ExcludeOperationIDs: util.ToPtr([]string{privateID})},
			overrides: []toolsets.OpenAPISourceKeyOverride{{Method: "Copy", Path: privatePath, SourceKey: privateID}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No invalid selection can produce a partially valid inventory.
			selected, err := SelectOperations(t.Context(), operations, tc.filter, tc.overrides, selectionFallbackLimitForTest)
			require.Error(t, err)
			require.Empty(t, selected)
			require.NotContains(t, err.Error(), "private-data")
		})
	}
}

// TestSelectOperationsValidatesFinalKeys checks that authored IDs and fallbacks
// occupy a single identity space, and overrides are applied before collision checks.
func TestSelectOperationsValidatesFinalKeys(t *testing.T) {
	const privatePath = "/private-data"
	const fallback = "GET " + privatePath
	operations := []Operation{
		{Method: "GET", Path: privatePath},
		{Method: "POST", Path: privatePath, OperationID: fallback},
	}
	selected, err := SelectOperations(t.Context(), operations, nil, nil, selectionFallbackLimitForTest)
	require.Error(t, err)
	require.Empty(t, selected)
	require.NotContains(t, err.Error(), "private-data")

	// Overriding the unnamed operation leaves a distinct final key for each.
	overrides := []toolsets.OpenAPISourceKeyOverride{{Method: "GET", Path: privatePath, SourceKey: "read"}}
	selected, err = SelectOperations(t.Context(), operations, nil, overrides, selectionFallbackLimitForTest)
	require.NoError(t, err)
	require.Equal(t, []SelectedOperation{
		{Operation: operations[0], SourceKey: "read"},
		{Operation: operations[1], SourceKey: fallback},
	}, selected)
}

// TestSelectOperationsBoundsFallbackKeys verifies that the budget counts only
// synthesized fallback bytes, including the method and separating space.
func TestSelectOperationsBoundsFallbackKeys(t *testing.T) {
	operations := []Operation{
		{Method: "GET", Path: "/a"},
		{Method: "GET", Path: "/b"},
		{Method: "GET", Path: "/named", OperationID: "documentKeyLargerThanTheBudget"},
	}
	const fallbackBytes = len("GET /a") + len("GET /b")

	// Multiple short fallbacks may exhaust the budget together.
	selected, err := SelectOperations(t.Context(), operations, nil, nil, fallbackBytes-1)
	require.ErrorIs(t, err, openapisource.ErrReferenceResolutionLimit)
	require.Empty(t, selected)

	// A single synthesized key fits exactly when the other identity comes
	// from an override, even when the literal keys exceed the limit.
	overrides := []toolsets.OpenAPISourceKeyOverride{{Method: "GET", Path: "/b", SourceKey: "overrideKeyLargerThanTheBudget"}}
	selected, err = SelectOperations(t.Context(), operations, nil, overrides, len("GET /a"))
	require.NoError(t, err)
	require.Equal(t, []SelectedOperation{
		{Operation: operations[0], SourceKey: "GET /a"},
		{Operation: operations[1], SourceKey: overrides[0].SourceKey},
		{Operation: operations[2], SourceKey: operations[2].OperationID},
	}, selected)
}

// TestSelectOperationsHonorsCancellation verifies that canceled selection
// returns the context error and no inventory.
func TestSelectOperationsHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	selected, err := SelectOperations(ctx, []Operation{{Method: "GET", Path: "/things"}}, nil, nil, selectionFallbackLimitForTest)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, selected)
}
