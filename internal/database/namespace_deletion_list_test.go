package database

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/stretchr/testify/require"
)

// TestNamespaceDeletionScans checks recovery and dependency discovery when an
// ancestor request arrives after one of its branches has started deleting.
func TestNamespaceDeletionScans(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	now := time.Date(2026, 10, 30, 12, 0, 0, 123456789, time.UTC)
	ctx := apctx.WithFixedClock(context.Background(), now)
	start := func(path string) *NamespaceDeletion {
		t.Helper()
		op, err := db.BeginNamespaceDeletion(ctx, path, time.Minute, func([]string) error { return nil })
		require.NoError(t, err)
		return op
	}
	leaves := func(id string) []string {
		t.Helper()
		paths, err := db.ListNamespaceDeletionLeaves(ctx, id, "")
		require.NoError(t, err)
		return paths
	}

	// Only the first two branches are descendants of root.team_A.
	for _, path := range []string{
		"root.team_A.nested.child", "root.team_A.other",
		"root.teamXA.child", "root.team_a.child", "root.team_A-dup.child",
	} {
		require.NoError(t, db.EnsureNamespaceByPath(ctx, path))
	}
	require.NoError(t, db.CreateNamespace(ctx, &Namespace{Path: "root.legacy", State: NamespaceStateDestroying}))
	nested := start("root.team_A.nested")
	ctx = apctx.WithFixedClock(ctx, now.Add(30*time.Second))
	outer := start("root.team_A")
	require.NotEqual(t, nested.ID, outer.ID)
	require.True(t, nested.Deadline.Before(outer.Deadline))
	interrupted := start("root.teamXA")
	start("root.team_a")
	start("root.team_A-dup")

	// Recovery must still find expired work and skip unowned legacy rows.
	ctx = apctx.WithFixedClock(ctx, now.Add(time.Hour))
	roots, err := db.ListNamespaceDeletionRoots(ctx, "", "")
	require.NoError(t, err)
	require.Len(t, roots, 5)
	deps, err := db.ListNamespaceDeletionRoots(ctx, outer.Root, "")
	require.NoError(t, err)
	require.Len(t, deps, 1)
	require.Equal(t, nested.ID, deps[0].ID)
	require.Equal(t, nested.Root, deps[0].Root)
	require.True(t, nested.Deadline.Equal(deps[0].Deadline))

	// Each operation can clean up only its own leaves.
	require.Equal(t, []string{"root.team_A.other"}, leaves(outer.ID))
	require.Equal(t, []string{"root.team_A.nested.child"}, leaves(nested.ID))
	require.NoError(t, db.DeleteNamespace(ctx, "root.team_A.other"))
	require.Empty(t, leaves(outer.ID))

	// Finishing the nested operation releases its parent, even though the
	// similarly named branches still have live children.
	require.NoError(t, db.DeleteNamespace(ctx, "root.team_A.nested.child"))
	require.Equal(t, []string{nested.Root}, leaves(nested.ID))
	require.NoError(t, db.DeleteNamespace(ctx, nested.Root))
	require.Empty(t, leaves(nested.ID))
	require.Equal(t, []string{outer.Root}, leaves(outer.ID))
	deps, err = db.ListNamespaceDeletionRoots(ctx, outer.Root, "")
	require.NoError(t, err)
	require.Empty(t, deps)

	// A stale worker cannot claim a surviving child whose owner disappeared.
	require.NoError(t, db.DeleteNamespace(ctx, interrupted.Root))
	require.Empty(t, leaves(interrupted.ID))

	// A wildcard is not a dependency root, and a missing ID cannot scan all leaves.
	_, err = db.ListNamespaceDeletionRoots(ctx, "root.**", "")
	require.Error(t, err)
	_, err = db.ListNamespaceDeletionLeaves(ctx, "", "")
	require.Error(t, err)
}

// TestNamespaceDeletionScanPages verifies exclusive positions remain valid
// when completed operations and leaves disappear between pages.
func TestNamespaceDeletionScanPages(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	ctx := apctx.WithFixedClock(context.Background(), time.Date(2026, 10, 30, 12, 0, 0, 123456789, time.UTC))
	allow := func([]string) error { return nil }

	// Build one extra dependency and one extra owned leaf beyond each page.
	require.NoError(t, db.EnsureNamespaceByPath(ctx, "root.parent"))
	for i := range NamespaceDeletionPageSize + 1 {
		path := fmt.Sprintf("root.parent.nested%03d", i)
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{Path: path}))
		_, err := db.BeginNamespaceDeletion(ctx, path, time.Minute, allow)
		require.NoError(t, err)
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{Path: fmt.Sprintf("root.parent.leaf%03d", i)}))
	}
	op, err := db.BeginNamespaceDeletion(ctx, "root.parent", time.Minute, allow)
	require.NoError(t, err)

	// Both queries stop at the cap and only return paths owned by their scope.
	roots, err := db.ListNamespaceDeletionRoots(ctx, op.Root, "")
	require.NoError(t, err)
	require.Len(t, roots, NamespaceDeletionPageSize)
	leaves, err := db.ListNamespaceDeletionLeaves(ctx, op.ID, "")
	require.NoError(t, err)
	require.Len(t, leaves, NamespaceDeletionPageSize)

	// Remove the cursor rows before resuming. Only the last entry remains.
	lastRoot := roots[len(roots)-1].Root
	lastLeaf := leaves[len(leaves)-1]
	require.NoError(t, db.DeleteNamespace(ctx, lastRoot))
	require.NoError(t, db.DeleteNamespace(ctx, lastLeaf))
	roots, err = db.ListNamespaceDeletionRoots(ctx, op.Root, lastRoot)
	require.NoError(t, err)
	require.Len(t, roots, 1)
	require.Equal(t, fmt.Sprintf("root.parent.nested%03d", NamespaceDeletionPageSize), roots[0].Root)
	leaves, err = db.ListNamespaceDeletionLeaves(ctx, op.ID, lastLeaf)
	require.NoError(t, err)
	require.Equal(t, []string{fmt.Sprintf("root.parent.leaf%03d", NamespaceDeletionPageSize)}, leaves)
}
