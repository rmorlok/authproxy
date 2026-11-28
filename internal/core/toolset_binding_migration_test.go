package core

import (
	"strings"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/common"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/stretchr/testify/require"
)

// publishedToolSetGenerationForMigration publishes a complete explicit
// inventory so the migration can pick a particular immutable generation.
func publishedToolSetGenerationForMigration(
	t *testing.T,
	r *toolSetReconcileTest,
	id apid.ID,
	templates ...toolsetschema.ToolTemplate,
) uint64 {
	t.Helper()
	definition := &toolsetschema.ToolSetDefinition{Source: toolsetschema.ToolSetSource{
		Explicit: &toolsetschema.ExplicitSource{Tools: templates},
	}}
	generation, err := r.service.CreateToolSetGeneration(r.ctx, id, releasePatch(toolsetschema.ToolSetReleaseStatePrimary, definition))
	require.NoError(t, err)
	return generation.GetGeneration()
}

// installedToolSetBindingForMigration reads the binding after reconciliation or
// replacement, including the persisted generation and progress counters.
func installedToolSetBindingForMigration(t *testing.T, r *toolSetReconcileTest, id, connection apid.ID) *database.ToolSetBinding {
	t.Helper()
	binding, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection)
	require.NoError(t, err)
	require.NotNil(t, binding.AppliedGeneration)
	return binding
}

// TestToolSetBindingMigrationAndRollback checks a single binding's complete
// inventory across two replacements, including retained source identity.
func TestToolSetBindingMigrationAndRollback(t *testing.T) {
	r := newToolSetReconcileTest(t)
	// Compare returned and stored timestamps even on providers that truncate
	// the original sub-microsecond clock value.
	r.ctx = apctx.WithFixedClock(r.ctx, time.Date(2026, 10, 30, 12, 0, 0, 123456789, time.UTC))
	labels := map[string]string{"provider": "calendar"}
	chosen := r.connection(t, "root.team_a", "migrate", database.ConnectionStateConfigured, labels)
	neighbor := r.connection(t, "root.team_a.sub", "keep", database.ConnectionStateConfigured, labels)
	original := toolTemplate("list")
	original.Metadata.Name = ""
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, original)
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	before := installedToolSetBindingForMigration(t, r, id, chosen.Id)
	otherBefore := installedToolSetBindingForMigration(t, r, id, neighbor.Id)
	beforeTools := r.generatedTools(t, before)
	require.Len(t, beforeTools, 1)
	retained := beforeTools[0]

	// Renaming the ToolSet must not rename surviving Tools whose templates
	// omit a name. Newly added keys can still use the new ToolSet name.
	name := common.ResourceName("renamed-calendar")
	rename := toolsetschema.NewToolSetPatch()
	rename.Metadata.Name = &name
	_, err := r.service.UpdateToolSet(r.ctx, id, rename)
	require.NoError(t, err)
	replacement := toolTemplate("list")
	replacement.Metadata.Name = ""
	replacement.Spec.ProxyHTTP.URL = "https://example.com/v2/list"
	generation := publishedToolSetGenerationForMigration(t, r, id, replacement, toolTemplate("write"))
	require.Equal(t, uint64(2), generation)
	require.Equal(t, uint64(1), *installedToolSetBindingForMigration(t, r, id, chosen.Id).AppliedGeneration)

	// Apply the replacement only to the addressed assignment.
	capture, err := r.service.captureToolSetBindingMigration(r.ctx, chosen.Id, id, generation)
	require.NoError(t, err)
	migrated, err := r.service.applyToolSetBindingMigration(r.ctx, capture)
	require.NoError(t, err)
	require.Equal(t, before.Id, migrated.Id)
	require.Equal(t, before.Epoch+1, migrated.Epoch)
	require.Equal(t, before.InventoryRevision+1, migrated.InventoryRevision)
	require.Equal(t, generation, *migrated.AppliedGeneration)
	stored := installedToolSetBindingForMigration(t, r, id, chosen.Id)
	require.True(t, migrated.UpdatedAt.Equal(stored.UpdatedAt))
	current := r.generatedTools(t, stored)
	require.Len(t, current, 2)
	require.Equal(t, retained.Id, current[0].Id)
	require.Equal(t, retained.Name, current[0].Name)
	require.True(t, retained.CreatedAt.Equal(current[0].CreatedAt))
	require.Equal(t, retained.ActiveRevision+1, current[0].ActiveRevision)
	require.Equal(t, "write", current[1].SourceKey)
	hydrated, err := r.service.GetTool(r.ctx, retained.Id)
	require.NoError(t, err)
	require.Equal(t, replacement.Spec.ProxyHTTP.URL, hydrated.GetResource().Spec.ProxyHTTP.URL)

	// Repeating migration to the current generation leaves counters and
	// revisions unchanged.
	same, err := r.service.captureToolSetBindingMigration(r.ctx, chosen.Id, id, generation)
	require.NoError(t, err)
	unchanged, err := r.service.applyToolSetBindingMigration(r.ctx, same)
	require.NoError(t, err)
	require.Equal(t, migrated.Epoch, unchanged.Epoch)
	require.Equal(t, migrated.InventoryRevision, unchanged.InventoryRevision)
	require.Equal(t, current[0].ActiveRevision, r.generatedTools(t, unchanged)[0].ActiveRevision)

	// Roll back to active generation 1. The migration's revisions remain
	// inspectable, and its newly added source key leaves the live inventory.
	rollback, err := r.service.captureToolSetBindingMigration(r.ctx, chosen.Id, id, 1)
	require.NoError(t, err)
	restored, err := r.service.applyToolSetBindingMigration(r.ctx, rollback)
	require.NoError(t, err)
	require.Equal(t, uint64(1), *restored.AppliedGeneration)
	require.Equal(t, migrated.InventoryRevision+1, restored.InventoryRevision)
	after := r.generatedTools(t, restored)
	require.Len(t, after, 1)
	require.Equal(t, retained.Id, after[0].Id)
	require.Equal(t, retained.Name, after[0].Name)
	require.Equal(t, retained.ActiveRevision+2, after[0].ActiveRevision)
	for i, generation := range []uint64{1, 2, 1} {
		revision, err := r.db.GetToolRevision(r.ctx, retained.Id, retained.ActiveRevision+uint64(i))
		require.NoError(t, err)
		require.Equal(t, generation, *revision.SourceGeneration)
	}
	_, err = r.db.GetCurrentToolRevision(r.ctx, current[1].Id)
	require.ErrorIs(t, err, database.ErrNotFound)

	otherAfter := installedToolSetBindingForMigration(t, r, id, neighbor.Id)
	require.Equal(t, otherBefore.AppliedGeneration, otherAfter.AppliedGeneration)
	require.Equal(t, otherBefore.InventoryRevision, otherAfter.InventoryRevision)
	require.Equal(t, otherBefore.Epoch, otherAfter.Epoch)
}

// TestToolSetBindingMigrationRollbackClearsExplicitNames checks retained live
// and retired identities whose latest revision came from a named template.
func TestToolSetBindingMigrationRollbackClearsExplicitNames(t *testing.T) {
	r := newToolSetReconcileTest(t)
	connection := r.connection(t, "root.team_a", "calendar", database.ConnectionStateConfigured, map[string]string{"provider": "calendar"})
	const initialName = "calendar-tools"
	const renamedToolSet = "renamed-calendar"
	list, search := toolTemplate("list"), toolTemplate("search")
	list.Metadata.Name, search.Metadata.Name = "", ""
	id := r.toolSet(t, initialName, toolsetschema.ToolSetReleaseStatePrimary, list, search)
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	original := r.generatedTools(t, installedToolSetBindingForMigration(t, r, id, connection.Id))
	require.Len(t, original, 2)

	migrate := func(generation uint64) []database.Tool {
		t.Helper()
		capture, err := r.service.captureToolSetBindingMigration(r.ctx, connection.Id, id, generation)
		require.NoError(t, err)
		binding, err := r.service.applyToolSetBindingMigration(r.ctx, capture)
		require.NoError(t, err)
		return r.generatedTools(t, binding)
	}

	// Generation 2 explicitly names both retained Tools.
	namedList, namedSearch := toolTemplate("list"), toolTemplate("search")
	namedList.Metadata.Name, namedSearch.Metadata.Name = "custom-list", "custom-search"
	generation := publishedToolSetGenerationForMigration(t, r, id, namedList, namedSearch)
	named := migrate(generation)
	require.Len(t, named, 2)
	for i, explicitName := range []string{"custom-list", "custom-search"} {
		require.Equal(t, original[i].Id, named[i].Id)
		require.True(t, strings.HasPrefix(string(named[i].Name), initialName+"-"+explicitName+"-"))
	}

	// Rename the ToolSet, then install a generation that omits the list key
	// while keeping search explicitly named.
	name := common.ResourceName(renamedToolSet)
	rename := toolsetschema.NewToolSetPatch()
	rename.Metadata.Name = &name
	_, err := r.service.UpdateToolSet(r.ctx, id, rename)
	require.NoError(t, err)
	generation = publishedToolSetGenerationForMigration(t, r, id, namedSearch)
	stillInstalled := migrate(generation)
	require.Len(t, stillInstalled, 1)
	require.Equal(t, original[1].Id, stillInstalled[0].Id)
	_, err = r.db.GetTool(r.ctx, original[0].Id)
	require.ErrorIs(t, err, database.ErrNotFound)

	// Rollback removes both explicit names. The retired list Tool must use
	// its own latest revision from generation 2, even though the binding
	// most recently installed generation 3, which did not contain list.
	restored := migrate(1)
	require.Len(t, restored, 2)
	for i, previous := range original {
		suffix, found := strings.CutPrefix(string(previous.Name), initialName+"-")
		require.True(t, found)
		require.Equal(t, previous.Id, restored[i].Id)
		require.Equal(t, previous.SourceKey, restored[i].SourceKey)
		require.Equal(t, common.ResourceName(renamedToolSet+"-"+suffix), restored[i].Name)
	}
	require.Equal(t, named[0].ActiveRevision+1, restored[0].ActiveRevision)
	require.Equal(t, stillInstalled[0].ActiveRevision+1, restored[1].ActiveRevision)
}

// TestToolSetBindingMigrationRejectsStaleCapture catches a migration whose
// original generation is installed again after other operations advanced the epoch.
func TestToolSetBindingMigrationRejectsStaleCapture(t *testing.T) {
	r := newToolSetReconcileTest(t)
	connection := r.connection(t, "root.team_a", "calendar", database.ConnectionStateConfigured, map[string]string{"provider": "calendar"})
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	target := publishedToolSetGenerationForMigration(t, r, id, toolTemplate("search"))

	stale, err := r.service.captureToolSetBindingMigration(r.ctx, connection.Id, id, target)
	require.NoError(t, err)
	// A second operation migrates and then rolls back before stale work runs.
	for _, generation := range []uint64{target, 1} {
		captured, err := r.service.captureToolSetBindingMigration(r.ctx, connection.Id, id, generation)
		require.NoError(t, err)
		_, err = r.service.applyToolSetBindingMigration(r.ctx, captured)
		require.NoError(t, err)
	}
	before := installedToolSetBindingForMigration(t, r, id, connection.Id)

	_, err = r.service.applyToolSetBindingMigration(r.ctx, stale)
	require.ErrorIs(t, err, ErrToolSetConflict)
	require.ErrorIs(t, err, database.ErrToolSetBindingEpochConflict)
	after := installedToolSetBindingForMigration(t, r, id, connection.Id)
	require.Equal(t, before.Epoch, after.Epoch)
	require.Equal(t, before.InventoryRevision, after.InventoryRevision)
	require.Equal(t, uint64(1), *after.AppliedGeneration)
}

// TestToolSetBindingMigrationRequiresEligibleTargetAndBinding verifies that
// migration cannot install a draft or bypass first-install reconciliation.
func TestToolSetBindingMigrationRequiresEligibleTargetAndBinding(t *testing.T) {
	r := newToolSetReconcileTest(t)
	labels := map[string]string{"provider": "calendar"}
	configured := r.connection(t, "root.team_a", "configured", database.ConnectionStateConfigured, labels)
	pending := r.connection(t, "root.team_a", "pending", database.ConnectionStateSetup, labels)
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	draft, err := r.service.CreateToolSetGeneration(r.ctx, id, nil)
	require.NoError(t, err)

	_, err = r.service.captureToolSetBindingMigration(r.ctx, configured.Id, id, draft.GetGeneration())
	require.ErrorIs(t, err, ErrToolSetConflict)
	require.ErrorIs(t, err, database.ErrToolSetInventoryGenerationConflict)
	_, err = r.service.captureToolSetBindingMigration(r.ctx, configured.Id, id, draft.GetGeneration()+1)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = r.service.captureToolSetBindingMigration(r.ctx, pending.Id, id, 1)
	require.ErrorIs(t, err, ErrToolSetConflict)

	// An installed binding still needs an eligible connection state.
	require.NoError(t, r.db.SetConnectionState(r.ctx, configured.Id, database.ConnectionStateDisabled))
	_, err = r.service.captureToolSetBindingMigration(r.ctx, configured.Id, id, 1)
	require.ErrorIs(t, err, ErrToolSetConflict)
	require.ErrorIs(t, err, database.ErrToolSetInventoryConnectionNotReady)

	binding, err := r.db.GetToolSetBindingForConnection(r.ctx, id, pending.Id)
	require.NoError(t, err)
	require.Nil(t, binding.AppliedGeneration)
	require.Empty(t, r.generatedTools(t, binding))
}

// TestToolSetBindingMigrationRechecksMembership catches a connection that
// stops matching after capture while the old installed inventory is still live.
func TestToolSetBindingMigrationRechecksMembership(t *testing.T) {
	r := newToolSetReconcileTest(t)
	connection := r.connection(t, "root.team_a", "calendar", database.ConnectionStateConfigured, map[string]string{"provider": "calendar"})
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	before := installedToolSetBindingForMigration(t, r, id, connection.Id)
	target := publishedToolSetGenerationForMigration(t, r, id, toolTemplate("search"))
	capture, err := r.service.captureToolSetBindingMigration(r.ctx, connection.Id, id, target)
	require.NoError(t, err)

	// Lose the match without removing the binding in a reconciliation pass.
	_, err = r.db.UpdateConnectionLabels(r.ctx, connection.Id, map[string]string{"provider": "email"})
	require.NoError(t, err)
	_, err = r.service.applyToolSetBindingMigration(r.ctx, capture)
	require.ErrorIs(t, err, ErrToolSetConflict)
	require.ErrorIs(t, err, database.ErrToolSetBindingMembershipConflict)

	after := installedToolSetBindingForMigration(t, r, id, connection.Id)
	require.Equal(t, before.InventoryRevision, after.InventoryRevision)
	require.Equal(t, uint64(1), *after.AppliedGeneration)
	require.Equal(t, "list", r.generatedTools(t, after)[0].SourceKey)
}
