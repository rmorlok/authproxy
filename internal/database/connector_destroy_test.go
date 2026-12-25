package database

import (
	"context"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/stretchr/testify/require"
)

// TestConnectorDestroyLifecycle follows a connector from preparation through
// disconnect and archival, including retries after each committed transition.
func TestConnectorDestroyLifecycle(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)
	ctx := apctx.WithFixedClock(context.Background(), changeTestNow)
	id := apid.New(apid.PrefixConnector)
	other := apid.New(apid.PrefixConnector)

	// A child namespace uses an older generation. Its disconnected row is
	// still live even if the usual disconnect-all scan would skip it.
	require.NoError(t, db.EnsureNamespaceByPath(ctx, "root.team.child"))
	for gen := uint64(1); gen <= 3; gen++ {
		cv := testConnectorWithDefinition(id, "root.team", "", gen)
		if gen < 3 {
			cv.GenerationState = ConnectorGenerationStatePrimary
		}
		require.NoError(t, db.UpsertConnectorGeneration(ctx, cv))
		stored, err := db.GetConnectorGeneration(ctx, id, gen)
		require.NoError(t, err)
		require.True(t, stored.UpdatedAt.Equal(cv.UpdatedAt))
		require.True(t, stored.DefinitionUpdatedAt.Equal(cv.DefinitionUpdatedAt))
	}
	require.NoError(t, db.UpsertConnectorGeneration(ctx, testConnectorWithDefinition(other, "root", "", 1)))
	conn := &Connection{
		Id: apid.New(apid.PrefixConnection), Namespace: "root.team.child",
		ConnectorId: id, ConnectorGeneration: 1, State: ConnectionStateDisconnected,
	}
	require.NoError(t, db.CreateConnection(ctx, conn))
	require.ErrorIs(t, db.FinalizeConnectorDestroy(ctx, id), ErrProtected)

	// Preparation retains definitions for revocation and never refreshes
	// timestamps on a replay after the first commit.
	prepared := changeTestNow.Add(time.Minute)
	ctx = apctx.WithFixedClock(ctx, prepared)
	require.NoError(t, db.PrepareConnectorDestroy(ctx, id))
	ctx = apctx.WithFixedClock(ctx, prepared.Add(time.Minute))
	require.NoError(t, db.PrepareConnectorDestroy(ctx, id))
	for gen, state := range []ConnectorGenerationState{
		ConnectorGenerationStateActive, ConnectorGenerationStateActive, ConnectorGenerationStateArchived,
	} {
		cv, err := db.GetConnectorGeneration(ctx, id, uint64(gen+1))
		require.NoError(t, err)
		require.Equal(t, ConnectorStateDestroying, cv.ConnectorState)
		require.Equal(t, state, cv.GenerationState)
		require.False(t, cv.EncryptedDefinition.IsZero())
		require.True(t, prepared.Truncate(time.Microsecond).Equal(cv.UpdatedAt))
		if gen > 0 {
			require.True(t, cv.UpdatedAt.Equal(cv.DefinitionUpdatedAt))
		}
	}

	// Neither a direct delete nor archiving every generation bypasses a live connection.
	require.ErrorIs(t, db.DeleteConnector(ctx, id), ErrConnectorDestroying)
	for _, gen := range []uint64{1, 2} {
		require.NoError(t, db.SetConnectorGenerationState(ctx, id, gen, ConnectorGenerationStateArchived))
	}
	require.ErrorIs(t, db.FinalizeConnectorDestroy(ctx, id), ErrConnectorNotRetired)
	require.NoError(t, db.DeleteConnection(ctx, conn.Id))

	// An unrelated connection must not block the final transaction.
	conn.Id, conn.ConnectorId = apid.New(apid.PrefixConnection), other
	require.NoError(t, db.CreateConnection(ctx, conn))
	finished := prepared.Add(2 * time.Minute)
	ctx = apctx.WithFixedClock(ctx, finished)
	require.NoError(t, db.FinalizeConnectorDestroy(ctx, id))
	ctx = apctx.WithFixedClock(ctx, finished.Add(time.Hour))
	require.NoError(t, db.FinalizeConnectorDestroy(ctx, id))

	// All four tombstones retain the original commit time. Their definitions
	// are hidden and neither provisioning nor pinned admission can revive them.
	for table, key := range map[string]string{ConnectorsTable: "id", ConnectorGenerationsTable: "connector_id"} {
		var count int
		at := finished.Truncate(time.Microsecond)
		err := s.sq.Select("count(*)").From(table).
			Where(sq.Eq{key: id, "deleted_at": at, "updated_at": at}).
			RunWith(raw).QueryRowContext(ctx).Scan(&count)
		require.NoError(t, err)
		if table == ConnectorsTable {
			require.Equal(t, 1, count)
			var lifecycle ConnectorState
			err = s.sq.Select("state").From(ConnectorsTable).Where(sq.Eq{"id": id}).
				RunWith(raw).QueryRowContext(ctx).Scan(&lifecycle)
			require.NoError(t, err)
			require.Equal(t, ConnectorStateDestroyed, lifecycle)
		} else {
			require.Equal(t, 3, count)
		}
	}
	_, err := db.GetConnectorGeneration(ctx, id, 1)
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, db.UpsertConnectorGeneration(ctx, testConnectorWithDefinition(id, "root.team", "", 4)), ErrNotFound)
	require.ErrorIs(t, db.PrepareConnectorDestroy(ctx, id), ErrNotFound)
	conn.Id, conn.ConnectorId = apid.New(apid.PrefixConnection), id
	require.ErrorIs(t, db.CreateConnection(ctx, conn), ErrNotFound)
	survivor, err := db.GetConnectorGeneration(ctx, other, 1)
	require.NoError(t, err)
	require.Equal(t, ConnectorStateDraft, survivor.ConnectorState)
	require.Equal(t, ConnectorGenerationStateDraft, survivor.GenerationState)

	// A legacy delete may leave a connection or an unarchived generation.
	// Check each independently before accepting a tombstone as complete.
	require.NoError(t, db.SetConnectorGenerationState(ctx, other, 1, ConnectorGenerationStateArchived))
	require.NoError(t, db.DeleteConnector(ctx, other))
	require.ErrorIs(t, db.FinalizeConnectorDestroy(ctx, other), ErrProtected)
	legacy := apid.New(apid.PrefixConnector)
	require.NoError(t, db.UpsertConnectorGeneration(ctx, testConnectorWithDefinition(legacy, "root", "", 1)))
	require.NoError(t, db.DeleteConnector(ctx, legacy))
	require.ErrorIs(t, db.FinalizeConnectorDestroy(ctx, legacy), ErrProtected)

	// An unknown ID has no evidence of preparation or completion.
	require.ErrorIs(t, db.PrepareConnectorDestroy(ctx, apid.New(apid.PrefixConnector)), ErrNotFound)
	require.ErrorIs(t, db.FinalizeConnectorDestroy(ctx, apid.New(apid.PrefixConnector)), ErrNotFound)
}

// TestConnectorDestroyWithoutPrimary separates marketplace availability from
// the destruction guard for connectors with a draft or a previously active release.
func TestConnectorDestroyWithoutPrimary(t *testing.T) {
	for _, state := range []ConnectorState{ConnectorStateDraft, ConnectorStateArchived} {
		t.Run(string(state), func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			ctx := apctx.WithFixedClock(context.Background(), changeTestNow)
			id := apid.New(apid.PrefixConnector)

			// Retire a primary but keep its generation active for pinned connections.
			first := testConnectorWithDefinition(id, "root", "", 1)
			first.GenerationState = ConnectorGenerationStatePrimary
			require.NoError(t, db.UpsertConnectorGeneration(ctx, first))
			require.NoError(t, db.SetConnectorGenerationState(ctx, id, 1, ConnectorGenerationStateActive))
			if state == ConnectorStateDraft {
				require.NoError(t, db.UpsertConnectorGeneration(ctx, testConnectorWithDefinition(id, "root", "", 2)))
			}
			stored, err := db.GetConnectorGeneration(ctx, id, 1)
			require.NoError(t, err)
			require.Equal(t, state, stored.ConnectorState)

			// Admission remains open until preparation, even without a primary.
			pinned := &Connection{
				Id: apid.New(apid.PrefixConnection), Namespace: "root",
				ConnectorId: id, ConnectorGeneration: 1, State: ConnectionStateConfigured,
			}
			require.NoError(t, db.CreateConnection(ctx, pinned))
			require.NoError(t, db.PrepareConnectorDestroy(ctx, id))
			late := *pinned
			late.Id = apid.New(apid.PrefixConnection)
			require.ErrorIs(t, db.CreateConnection(ctx, &late), ErrConnectorDestroying)

			// Preparing a draft archives it. Archiving the last active release
			// must leave the parent destroying until the connection is gone.
			require.NoError(t, db.SetConnectorGenerationState(ctx, id, 1, ConnectorGenerationStateArchived))
			stored, err = db.GetConnectorGeneration(ctx, id, 1)
			require.NoError(t, err)
			require.Equal(t, ConnectorStateDestroying, stored.ConnectorState)
			require.ErrorIs(t, db.FinalizeConnectorDestroy(ctx, id), ErrConnectorNotRetired)
			require.NoError(t, db.DeleteConnection(ctx, pinned.Id))
			require.NoError(t, db.FinalizeConnectorDestroy(ctx, id))
		})
	}
}

// TestConnectorDestroyAdmission verifies that late provisioning, restoration
// and migration leave both the connection and its connector unchanged.
func TestConnectorDestroyAdmission(t *testing.T) {
	f := newConnectionChangeFixture(t)
	db, ctx, id := f.s, f.ctx, f.connectorId
	other := apid.New(apid.PrefixConnector)
	require.NoError(t, db.UpsertConnectorGeneration(ctx, testConnectorWithDefinition(other, "root", "", 1)))
	foreign := &Connection{
		Id: apid.New(apid.PrefixConnection), Namespace: "root.team",
		ConnectorId: other, ConnectorGeneration: 1, State: ConnectionStateConfigured,
	}
	require.NoError(t, db.CreateConnection(ctx, foreign))
	require.NoError(t, db.PrepareConnectorDestroy(ctx, id))
	require.NoError(t, db.SetConnectionState(ctx, f.conn, ConnectionStateDisconnecting))
	f.drain(t)

	// Reject every attempt to publish, provision or modify the retiring connector.
	for _, state := range []ConnectorGenerationState{
		ConnectorGenerationStatePrimary, ConnectorGenerationStateDraft, ConnectorGenerationStateActive,
	} {
		require.ErrorIs(t, db.SetConnectorGenerationState(ctx, id, 1, state), ErrConnectorDestroying)
	}
	cv := testConnectorWithDefinition(id, "root.team", "", 2)
	cv.Labels = Labels{"attempt": "late"}
	require.ErrorIs(t, db.UpsertConnectorGeneration(ctx, cv), ErrConnectorDestroying)
	require.ErrorIs(t, db.UpdateConnectorName(ctx, id, "renamed"), ErrConnectorDestroying)
	_, err := db.UpdateConnectorLabels(ctx, id, cv.Labels)
	require.ErrorIs(t, err, ErrConnectorDestroying)
	_, err = db.UpdateConnectorAnnotations(ctx, id, map[string]string{"late": "true"})
	require.ErrorIs(t, err, ErrConnectorDestroying)

	// Force-state and migration cannot revive, enter or escape a retiring connector.
	for _, state := range []ConnectionState{ConnectionStateSetup, ConnectionStateConfigured, ConnectionStateDisabled} {
		require.ErrorIs(t, db.SetConnectionState(ctx, f.conn, state), ErrConnectorDestroying)
	}
	for _, update := range []ConnectionGenerationMigrationUpdate{
		{Id: f.conn, ConnectorId: id, ConnectorGeneration: 2},
		{Id: f.conn, ConnectorId: other, ConnectorGeneration: 1},
		{Id: foreign.Id, ConnectorId: id, ConnectorGeneration: 1},
	} {
		_, err := db.UpdateConnectionForGenerationMigration(ctx, update)
		require.ErrorIs(t, err, ErrConnectorDestroying)
	}
	require.Empty(t, f.drain(t))
	stored, err := db.GetConnection(ctx, f.conn)
	require.NoError(t, err)
	require.Equal(t, id, stored.ConnectorId)
	require.Equal(t, ConnectionStateDisconnecting, stored.State)

	// The normal disconnect path can still retire existing work.
	require.NoError(t, db.SetConnectionState(ctx, f.conn, ConnectionStateDisconnected))
	require.NoError(t, db.DeleteConnection(ctx, f.conn))
}

// TestConnectorDestroyRollback exercises both lifecycle transactions with an
// unavailable outbox. The failed attempt must leave a complete, retryable row.
func TestConnectorDestroyRollback(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	ctx := apctx.WithFixedClock(context.Background(), changeTestNow)
	id := apid.New(apid.PrefixConnector)
	primary := testConnectorWithDefinition(id, "root", "", 1)
	primary.GenerationState = ConnectorGenerationStatePrimary
	require.NoError(t, db.UpsertConnectorGeneration(ctx, primary))
	setOutbox := func(available bool) {
		t.Helper()
		query := "ALTER TABLE resource_changes RENAME TO unavailable"
		if available {
			query = "ALTER TABLE unavailable RENAME TO resource_changes"
		}
		_, err := raw.ExecContext(ctx, query)
		require.NoError(t, err)
	}

	// Losing the State event rolls back both demotion and the connector lifecycle change.
	setOutbox(false)
	require.ErrorContains(t, db.PrepareConnectorDestroy(ctx, id), "resource_changes")
	setOutbox(true)
	stored, err := db.GetConnectorGeneration(ctx, id, 1)
	require.NoError(t, err)
	require.Equal(t, ConnectorStateActive, stored.ConnectorState)
	require.Equal(t, ConnectorGenerationStatePrimary, stored.GenerationState)
	require.ErrorIs(t, db.FinalizeConnectorDestroy(ctx, id), ErrProtected)

	// A live, unarchived generation alone still blocks the retry.
	require.NoError(t, db.PrepareConnectorDestroy(ctx, id))
	require.ErrorIs(t, db.FinalizeConnectorDestroy(ctx, id), ErrConnectorNotRetired)
	require.NoError(t, db.SetConnectorGenerationState(ctx, id, 1, ConnectorGenerationStateArchived))

	// Losing the Deleted event leaves the retired definition visible.
	setOutbox(false)
	require.ErrorContains(t, db.FinalizeConnectorDestroy(ctx, id), "resource_changes")
	setOutbox(true)
	stored, err = db.GetConnectorGeneration(ctx, id, 1)
	require.NoError(t, err)
	require.Equal(t, ConnectorStateDestroying, stored.ConnectorState)
	require.Equal(t, ConnectorGenerationStateArchived, stored.GenerationState)
	require.NoError(t, db.FinalizeConnectorDestroy(ctx, id))
}
