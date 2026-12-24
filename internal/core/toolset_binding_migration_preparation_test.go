package core

import (
	"context"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/stretchr/testify/require"
)

// TestToolSetBindingMigrationFailedPreparationKeepsInventory verifies that no
// part of a mixed replacement is activated if JavaScript initialization fails.
func TestToolSetBindingMigrationFailedPreparationKeepsInventory(t *testing.T) {
	r := newToolSetReconcileTest(t)
	connection := r.connection(t, "root.team_a", "calendar", database.ConnectionStateConfigured,
		map[string]string{"provider": "calendar"})
	toolSetJavascriptConnector(t, r, connection, 1, `function supported() { return false; }`)

	// Install a working inventory on the connection's pinned helper generation.
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	before := installedToolSetBindingForMigration(t, r, id, connection.Id)
	tools := r.generatedTools(t, before)
	require.Len(t, tools, 1)
	revision, err := r.db.GetCurrentToolRevision(r.ctx, tools[0].Id)
	require.NoError(t, err)

	// Static publication accepts the source. During migration, the HTTP
	// template is prepared first, then initialization sees the pinned helper.
	target := publishedToolSetGenerationForMigration(t, r, id, toolTemplate("search"), javascriptToolTemplate("javascript", `
		if (!supported()) throw "private helper incompatibility";
		async function execute() { return {}; }
	`))
	migration, err := r.service.captureToolSetBindingMigration(r.ctx, connection.Id, id, target)
	require.NoError(t, err)
	_, err = r.service.applyToolSetBindingMigration(r.ctx, migration)
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.ErrorContains(t, err, `template "javascript" initialization`)
	require.NotContains(t, err.Error(), "private helper incompatibility")

	// The installed pin, inventory counters, and active Tool revision survive.
	after := installedToolSetBindingForMigration(t, r, id, connection.Id)
	require.Equal(t, before.Id, after.Id)
	require.Equal(t, before.Epoch, after.Epoch)
	require.Equal(t, before.InventoryRevision, after.InventoryRevision)
	require.Equal(t, before.AppliedGeneration, after.AppliedGeneration)
	current := r.generatedTools(t, after)
	require.Len(t, current, 1)
	require.Equal(t, tools[0].Id, current[0].Id)
	require.Equal(t, "list", current[0].SourceKey)
	unchanged, err := r.db.GetCurrentToolRevision(r.ctx, current[0].Id)
	require.NoError(t, err)
	require.Equal(t, revision.Revision, unchanged.Revision)
	require.Equal(t, revision.DefinitionDigest, unchanged.DefinitionDigest)
}

// selectorChangeBeforeToolSetMigrationDB updates the selector immediately
// before the real replacement transaction starts.
type selectorChangeBeforeToolSetMigrationDB struct {
	database.DB
	toolSetID apid.ID
}

// ReplaceExplicitToolSetInventory lets preparation finish against the original
// selector, then changes it while keeping the connection selected.
func (d *selectorChangeBeforeToolSetMigrationDB) ReplaceExplicitToolSetInventory(
	ctx context.Context,
	install database.ToolSetInventoryInstall,
	expectedGeneration uint64,
) (*database.ToolSetBinding, error) {
	_, err := d.DB.WriteToolSetRelease(ctx, d.toolSetID, database.ToolSetReleaseWrite{
		Selector: &toolsetschema.ConnectionSelector{
			Namespace:   "root.team_a",
			MatchLabels: map[string]string{"provider": "calendar"},
		},
		ExpectedSelectorRevision: install.ExpectedSelectorRevision,
	})
	if err != nil {
		return nil, err
	}
	return d.DB.ReplaceExplicitToolSetInventory(ctx, install, expectedGeneration)
}

// TestToolSetBindingMigrationRejectsSelectorChangeAtCommit checks that a
// selector change during preparation invalidates an otherwise eligible write.
func TestToolSetBindingMigrationRejectsSelectorChangeAtCommit(t *testing.T) {
	r := newToolSetReconcileTest(t)
	connection := r.connection(t, "root.team_a", "calendar", database.ConnectionStateConfigured,
		map[string]string{"provider": "calendar"})
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	before := installedToolSetBindingForMigration(t, r, id, connection.Id)
	target := publishedToolSetGenerationForMigration(t, r, id, toolTemplate("search"))
	migration, err := r.service.captureToolSetBindingMigration(r.ctx, connection.Id, id, target)
	require.NoError(t, err)

	// Advance the selector revision after preparation, with no membership loss.
	r.service.db = &selectorChangeBeforeToolSetMigrationDB{DB: r.db, toolSetID: id}
	_, err = r.service.applyToolSetBindingMigration(r.ctx, migration)
	require.ErrorIs(t, err, ErrToolSetConflict)
	require.ErrorIs(t, err, database.ErrToolSetSelectorRevisionConflict)
	logical, err := r.db.GetToolSet(r.ctx, id)
	require.NoError(t, err)
	require.Equal(t, migration.selectorRevision+1, logical.SelectorRevision)

	// A stale candidate cannot change the binding or its live Tools.
	after := installedToolSetBindingForMigration(t, r, id, connection.Id)
	require.Equal(t, before.Epoch, after.Epoch)
	require.Equal(t, before.InventoryRevision, after.InventoryRevision)
	require.Equal(t, before.AppliedGeneration, after.AppliedGeneration)
	current := r.generatedTools(t, after)
	require.Len(t, current, 1)
	require.Equal(t, "list", current[0].SourceKey)
}
