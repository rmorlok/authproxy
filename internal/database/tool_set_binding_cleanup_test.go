package database

import (
	"fmt"
	"math"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

// TestRetireToolSetBindingsWithDeletedParents confirms cleanup retires both
// pending bindings and installed inventories while preserving their history.
func TestRetireToolSetBindingsWithDeletedParents(t *testing.T) {
	for _, parents := range []struct {
		name       string
		toolSet    bool
		connection bool
	}{
		{name: "toolset", toolSet: true},
		{name: "connection", connection: true},
		{name: "both", toolSet: true, connection: true},
	} {
		t.Run(parents.name, func(t *testing.T) {
			f := installedInventoryForTest(t, 2)
			s := f.db.(*service)
			// Give each parent a pending binding and keep a separate live pair.
			otherToolSet := toolSetForDatabaseTest(f.toolSet.Namespace, "other-tools")
			require.NoError(t, f.db.CreateToolSet(f.ctx, otherToolSet))
			otherConnection := standaloneToolConnectionForTest(t, f.ctx, f.db, f.connection.Namespace)
			_, err := f.db.UpdateConnectionLabels(f.ctx, otherConnection.Id, map[string]string{"env": "prod"})
			require.NoError(t, err)
			toolSetPending, err := f.db.CreateToolSetBinding(f.ctx, f.toolSet.Id, otherConnection.Id, f.toolSet.SelectorRevision)
			require.NoError(t, err)
			connectionPending, err := f.db.CreateToolSetBinding(f.ctx, otherToolSet.Id, f.connection.Id, otherToolSet.SelectorRevision)
			require.NoError(t, err)
			unaffected, err := f.db.CreateToolSetBinding(f.ctx, otherToolSet.Id, otherConnection.Id, otherToolSet.SelectorRevision)
			require.NoError(t, err)

			// A standalone Tool on the same connection has its own lifecycle.
			standalone := &Tool{
				Id:           apid.New(apid.PrefixTool),
				Namespace:    f.connection.Namespace,
				ConnectionId: f.connection.Id,
				Description:  "Read a standalone resource.",
				Verbs:        []string{"read"},
			}
			_, err = f.db.CreateStandaloneTool(f.ctx, standalone, f.request.Tools[0].EncryptedDefinition, toolDefinitionDigestForTest)
			require.NoError(t, err)
			standaloneBefore := readToolRowForTest(t, f.ctx, f.db, standalone.Id)
			revisions := make([]*ToolRevision, 0, len(f.request.Tools))
			for _, prepared := range f.request.Tools {
				revision, err := f.db.GetToolRevision(f.ctx, prepared.Tool.Id, 1)
				require.NoError(t, err)
				revisions = append(revisions, revision)
			}

			// Parent deletion hides the inventory immediately, before the sweep
			// writes any tombstones. Track which additional pairs it should retire.
			retiring := []*ToolSetBinding{f.binding}
			live := []*ToolSetBinding{unaffected}
			if parents.toolSet {
				require.NoError(t, f.db.DeleteToolSet(f.ctx, f.toolSet.Id))
				retiring = append(retiring, toolSetPending)
			} else {
				live = append(live, toolSetPending)
			}
			if parents.connection {
				require.NoError(t, f.db.DeleteConnection(f.ctx, f.connection.Id))
				retiring = append(retiring, connectionPending)
			} else {
				live = append(live, connectionPending)
			}
			_, err = f.db.GetCurrentToolRevision(f.ctx, f.request.Tools[0].Tool.Id)
			require.ErrorIs(t, err, ErrNotFound)
			require.Nil(t, readInventoryBindingForTest(t, f).DeletedAt)
			for _, prepared := range f.request.Tools {
				require.Nil(t, readToolRowForTest(t, f.ctx, f.db, prepared.Tool.Id).DeletedAt)
			}

			// Retire the installed binding once, even when both parents were
			// deleted. Pending bindings retire without acquiring an inventory.
			cleanupCtx := apctx.WithFixedClock(f.ctx, apctx.GetClock(f.ctx).Now().Add(time.Hour+123456789*time.Nanosecond))
			retired, err := f.db.RetireToolSetBindingsWithDeletedParents(cleanupCtx)
			require.NoError(t, err)
			require.Equal(t, int64(len(retiring)), retired)
			for _, original := range retiring {
				fixture := *f
				fixture.binding = original
				stored := readInventoryBindingForTest(t, &fixture)
				require.NotNil(t, stored.DeletedAt)
				require.True(t, stored.UpdatedAt.Equal(*stored.DeletedAt))
				require.Equal(t, original.Epoch+1, stored.Epoch)
				require.Equal(t, original.InventoryRevision, stored.InventoryRevision)
				require.Equal(t, original.AppliedGeneration, stored.AppliedGeneration)
			}
			bindingTombstone := readInventoryBindingForTest(t, f)
			for i, prepared := range f.request.Tools {
				stored := readToolRowForTest(t, f.ctx, f.db, prepared.Tool.Id)
				require.NotNil(t, stored.DeletedAt)
				require.True(t, stored.DeletedAt.Equal(*bindingTombstone.DeletedAt))
				require.Equal(t, revisions[i].Revision, stored.ActiveRevision)
				// Read physical history because its Tool is now a tombstone.
				var revision ToolRevision
				err := s.sq.Select(revision.cols()...).From(ToolRevisionsTable).
					Where(sq.Eq{"tool_id": stored.Id, "revision": stored.ActiveRevision}).
					RunWith(s.db).QueryRowContext(f.ctx).Scan(revision.fields()...)
				require.NoError(t, err)
				require.Equal(t, revisions[i], &revision)
			}

			// Retry is a no-op and leaves live pairs and standalone Tools intact.
			again, err := f.db.RetireToolSetBindingsWithDeletedParents(cleanupCtx)
			require.NoError(t, err)
			require.Zero(t, again)
			require.Equal(t, bindingTombstone, readInventoryBindingForTest(t, f))
			for _, original := range live {
				stored, err := f.db.GetToolSetBinding(f.ctx, original.Id)
				require.NoError(t, err)
				require.Equal(t, original.Epoch, stored.Epoch)
				require.Nil(t, stored.DeletedAt)
			}
			require.Equal(t, standaloneBefore, readToolRowForTest(t, f.ctx, f.db, standalone.Id))
		})
	}
}

// TestRetireToolSetBindingsWithDeletedParentsPages exercises a mutating walk
// beyond one page and verifies that one failed binding does not hide later work.
func TestRetireToolSetBindingsWithDeletedParentsPages(t *testing.T) {
	ctx, db, _, connection := toolSetBindingParentsForTest(t)
	s := db.(*service)
	// One parent has more pending bindings than fit in a page.
	const count = toolSetBindingCleanupPageSize + 1
	for i := range count {
		toolSet := toolSetForDatabaseTest(connection.Namespace, common.ResourceName(fmt.Sprintf("cleanup-%d", i)))
		require.NoError(t, db.CreateToolSet(ctx, toolSet))
		_, err := db.CreateToolSetBinding(ctx, toolSet.Id, connection.Id, toolSet.SelectorRevision)
		require.NoError(t, err)
	}
	require.NoError(t, db.DeleteConnection(ctx, connection.Id))

	// The first candidate's exhausted epoch forces the removal primitive to
	// fail. The sweep still reaches the next page and reports partial progress.
	var first apid.ID
	err := s.sq.Select("id").From(ToolSetBindingsTable).
		OrderBy("id ASC").Limit(1).RunWith(s.db).QueryRowContext(ctx).Scan(&first)
	require.NoError(t, err)
	_, err = s.sq.Update(ToolSetBindingsTable).
		Set("epoch", int64(math.MaxInt64)).Where(sq.Eq{"id": first}).RunWith(s.db).ExecContext(ctx)
	require.NoError(t, err)
	retired, err := db.RetireToolSetBindingsWithDeletedParents(ctx)
	require.ErrorContains(t, err, "epoch")
	require.Equal(t, int64(count-1), retired)

	// Restore the seeded epoch to simulate a repaired row. The next run
	// finds just that pending binding and resumes cleanup.
	_, err = s.sq.Update(ToolSetBindingsTable).
		Set("epoch", 1).Where(sq.Eq{"id": first}).RunWith(s.db).ExecContext(ctx)
	require.NoError(t, err)
	retired, err = db.RetireToolSetBindingsWithDeletedParents(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), retired)
	retired, err = db.RetireToolSetBindingsWithDeletedParents(ctx)
	require.NoError(t, err)
	require.Zero(t, retired)
}
