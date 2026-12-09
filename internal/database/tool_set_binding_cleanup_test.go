package database

import (
	"fmt"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

// TestListToolSetBindingsWithDeletedParent selects installed and pending
// assignments under each parent type and excludes retired assignments.
func TestListToolSetBindingsWithDeletedParent(t *testing.T) {
	f := installedInventoryForTest(t, 1)

	// Create two cross-linked parents so a deletion applies to only one axis.
	otherToolSet := toolSetForDatabaseTest(f.toolSet.Namespace, "other-tools")
	require.NoError(t, f.db.CreateToolSet(f.ctx, otherToolSet))
	otherConnection := standaloneToolConnectionForTest(t, f.ctx, f.db, f.connection.Namespace)
	_, err := f.db.UpdateConnectionLabels(f.ctx, otherConnection.Id, map[string]string{"env": "prod"})
	require.NoError(t, err)
	bind := func(toolSet *ToolSet, connectionID apid.ID) ToolSetBindingCleanupCandidate {
		binding, err := f.db.CreateToolSetBinding(f.ctx, toolSet.Id, connectionID, toolSet.SelectorRevision)
		require.NoError(t, err)
		return ToolSetBindingCleanupCandidate{Id: binding.Id, Epoch: binding.Epoch}
	}
	installed := ToolSetBindingCleanupCandidate{Id: f.binding.Id, Epoch: f.binding.Epoch}
	toolSetPending := bind(f.toolSet, otherConnection.Id)
	connectionPending := bind(otherToolSet, f.connection.Id)
	otherPending := bind(otherToolSet, otherConnection.Id)

	requireCandidates := func(kind ResourceChangeKind, parentID apid.ID, want ...ToolSetBindingCleanupCandidate) {
		t.Helper()
		got, err := f.db.ListToolSetBindingsWithDeletedParent(f.ctx, kind, parentID, apid.Nil)
		require.NoError(t, err)
		require.ElementsMatch(t, want, got)
	}

	// Live parents and valid but absent parent IDs supply no candidates.
	requireCandidates(ResourceChangeKindToolSet, apid.Nil)
	requireCandidates(ResourceChangeKindConnection, apid.Nil)
	requireCandidates(ResourceChangeKindToolSet, apid.New(apid.PrefixToolSet))

	// Deleting a ToolSet finds both its installed and pending assignments.
	require.NoError(t, f.db.DeleteToolSet(f.ctx, f.toolSet.Id))
	requireCandidates(ResourceChangeKindToolSet, f.toolSet.Id, installed, toolSetPending)
	requireCandidates(ResourceChangeKindToolSet, otherToolSet.Id)
	requireCandidates(ResourceChangeKindConnection, apid.Nil)

	// Deleting a connection finds its assignments even if the other parent
	// was also deleted. The connection scan only follows its own parent type.
	require.NoError(t, f.db.DeleteConnection(f.ctx, otherConnection.Id))
	requireCandidates(ResourceChangeKindConnection, otherConnection.Id, toolSetPending, otherPending)
	requireCandidates(ResourceChangeKindConnection, f.connection.Id)
	requireCandidates(ResourceChangeKindConnection, apid.Nil, toolSetPending, otherPending)

	// Global scans include both deleted ToolSets and targeted scans stay scoped.
	require.NoError(t, f.db.DeleteToolSet(f.ctx, otherToolSet.Id))
	requireCandidates(ResourceChangeKindToolSet, apid.Nil, installed, toolSetPending, connectionPending, otherPending)
	requireCandidates(ResourceChangeKindToolSet, f.toolSet.Id, installed, toolSetPending)
	requireCandidates(ResourceChangeKindToolSet, otherToolSet.Id, connectionPending, otherPending)

	// The shared retirement writer hides a binding from both cleanup paths.
	require.NoError(t, f.db.DeleteToolSetBinding(f.ctx, toolSetPending.Id, toolSetPending.Epoch, 0))
	requireCandidates(ResourceChangeKindToolSet, f.toolSet.Id, installed)
	requireCandidates(ResourceChangeKindConnection, otherConnection.Id, otherPending)
}

// TestListToolSetBindingsWithDeletedParentPages verifies the page cap and an
// exclusive cursor that can continue after retirement removes the cursor row.
func TestListToolSetBindingsWithDeletedParentPages(t *testing.T) {
	ctx, db, _, connection := toolSetBindingParentsForTest(t)

	// One deleted parent has more pending bindings than fit in a page.
	for i := range ToolSetBindingCleanupPageSize + 1 {
		toolSet := toolSetForDatabaseTest(connection.Namespace, common.ResourceName(fmt.Sprintf("cleanup-%d", i)))
		require.NoError(t, db.CreateToolSet(ctx, toolSet))
		_, err := db.CreateToolSetBinding(ctx, toolSet.Id, connection.Id, toolSet.SelectorRevision)
		require.NoError(t, err)
	}
	require.NoError(t, db.DeleteConnection(ctx, connection.Id))

	first, err := db.ListToolSetBindingsWithDeletedParent(ctx, ResourceChangeKindConnection, apid.Nil, apid.Nil)
	require.NoError(t, err)
	require.Len(t, first, ToolSetBindingCleanupPageSize)
	last := first[len(first)-1]
	remaining, err := db.ListToolSetBindingsWithDeletedParent(ctx, ResourceChangeKindConnection, apid.Nil, last.Id)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.NotContains(t, first, remaining[0])

	// Retiring the cursor row does not shift the next bound or hide work.
	require.NoError(t, db.DeleteToolSetBinding(ctx, last.Id, last.Epoch, 0))
	afterRetirement, err := db.ListToolSetBindingsWithDeletedParent(ctx, ResourceChangeKindConnection, apid.Nil, last.Id)
	require.NoError(t, err)
	require.Equal(t, remaining, afterRetirement)
	exhausted, err := db.ListToolSetBindingsWithDeletedParent(ctx, ResourceChangeKindConnection, apid.Nil, remaining[0].Id)
	require.NoError(t, err)
	require.Empty(t, exhausted)
}

// TestListToolSetBindingsWithDeletedParentValidatesAddress keeps the cleanup
// scan scoped to supported parent kinds, typed IDs, and typed positions.
func TestListToolSetBindingsWithDeletedParentValidatesAddress(t *testing.T) {
	ctx, db, toolSet, connection := toolSetBindingParentsForTest(t)

	_, err := db.ListToolSetBindingsWithDeletedParent(ctx, ResourceChangeKindConnector, apid.Nil, apid.Nil)
	require.ErrorContains(t, err, "parent kind")
	_, err = db.ListToolSetBindingsWithDeletedParent(ctx, ResourceChangeKindToolSet, connection.Id, apid.Nil)
	require.ErrorContains(t, err, "parent id")
	_, err = db.ListToolSetBindingsWithDeletedParent(ctx, ResourceChangeKindConnection, toolSet.Id, apid.Nil)
	require.ErrorContains(t, err, "parent id")
	_, err = db.ListToolSetBindingsWithDeletedParent(ctx, ResourceChangeKindToolSet, toolSet.Id, connection.Id)
	require.ErrorContains(t, err, "cleanup position")
}
