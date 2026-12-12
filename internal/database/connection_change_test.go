package database

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/stretchr/testify/require"
)

// connectionChangeFixture is a namespace with a connector and two connections
// in it, plus a connection in a sibling namespace, with the outbox drained so
// each test sees only the changes its own writes record.
type connectionChangeFixture struct {
	s           *service
	ctx         context.Context
	connectorId apid.ID
	conn        apid.ID // in root.team
	peer        apid.ID // also in root.team, on the same connector
	other       apid.ID // in root.other, on the same connector
}

// newConnectionChangeFixture creates the fixture's resources and drains the
// changes their creation recorded.
func newConnectionChangeFixture(t *testing.T) *connectionChangeFixture {
	t.Helper()
	_, db := MustApplyBlankTestDbConfig(t, nil)
	f := &connectionChangeFixture{
		s:           db.(*service),
		ctx:         apctx.WithFixedClock(context.Background(), changeTestNow),
		connectorId: apid.New(apid.PrefixConnector),
		conn:        apid.New(apid.PrefixConnection),
		peer:        apid.New(apid.PrefixConnection),
		other:       apid.New(apid.PrefixConnection),
	}

	for _, path := range []string{"root.team", "root.other"} {
		require.NoError(t, db.CreateNamespace(f.ctx, &Namespace{Path: path, State: NamespaceStateActive}))
	}
	require.NoError(t, db.UpsertConnectorGeneration(f.ctx, &ConnectorWithDefinition{
		Id:                  f.connectorId,
		Generation:          1,
		Namespace:           "root.team",
		State:               ConnectorGenerationStateDraft,
		Labels:              Labels{"type": "calendar"},
		EncryptedDefinition: encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "d"},
	}))
	for id, namespace := range map[apid.ID]string{f.conn: "root.team", f.peer: "root.team", f.other: "root.other"} {
		f.create(t, id, namespace)
	}

	f.drain(t)
	return f
}

// create makes a connection on the fixture's connector.
func (f *connectionChangeFixture) create(t *testing.T, id apid.ID, namespace string) {
	t.Helper()
	require.NoError(t, f.s.CreateConnection(f.ctx, &Connection{
		Id:                  id,
		Namespace:           namespace,
		ConnectorId:         f.connectorId,
		ConnectorGeneration: 1,
		State:               ConnectionStateSetup,
		Labels:              Labels{"env": "prod"},
	}))
}

// drain claims and publishes every pending change and returns them as records
// in id order, so assertions compare what was recorded, not when.
func (f *connectionChangeFixture) drain(t *testing.T) []ResourceChangeRecord {
	t.Helper()
	claim, err := f.s.ClaimResourceChanges(f.ctx, 1000, time.Minute)
	require.NoError(t, err)
	_, err = f.s.MarkResourceChangesPublished(f.ctx, claim)
	require.NoError(t, err)

	var records []ResourceChangeRecord
	for _, change := range claim.Changes {
		records = append(records, change.ResourceChangeRecord)
	}
	return records
}

// connectionRecord builds the change record a connection write is expected to
// record.
func connectionRecord(id apid.ID, namespace string, aspects ResourceChangeAspects) ResourceChangeRecord {
	return ResourceChangeRecord{
		Kind:       ResourceChangeKindConnection,
		ResourceId: id,
		Namespace:  namespace,
		Aspects:    aspects,
	}
}

// TestConnectionWritesRecordChanges checks each connection write method records
// exactly its aspects, and that writes changing nothing watched record nothing.
func TestConnectionWritesRecordChanges(t *testing.T) {
	labels := ResourceChangeAspectLabels

	t.Run("create records created and labels", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		id := apid.New(apid.PrefixConnection)

		// A new connection is both created and given its first labels.
		f.create(t, id, "root.team")
		require.Equal(t, []ResourceChangeRecord{
			connectionRecord(id, "root.team", ResourceChangeAspectCreated|labels),
		}, f.drain(t))
	})

	t.Run("set state records only a real state change", func(t *testing.T) {
		f := newConnectionChangeFixture(t)

		// Moving to a new state records a state change.
		require.NoError(t, f.s.SetConnectionState(f.ctx, f.conn, ConnectionStateConfigured))
		require.Equal(t, []ResourceChangeRecord{
			connectionRecord(f.conn, "root.team", ResourceChangeAspectState),
		}, f.drain(t))

		// Setting the same state again succeeds but records nothing.
		require.NoError(t, f.s.SetConnectionState(f.ctx, f.conn, ConnectionStateConfigured))
		require.Empty(t, f.drain(t))

		// A missing connection is still reported and records nothing.
		err := f.s.SetConnectionState(f.ctx, apid.New(apid.PrefixConnection), ConnectionStateConfigured)
		require.ErrorIs(t, err, ErrNotFound)
		require.Empty(t, f.drain(t))
	})

	t.Run("user label writes record only when effective labels differ", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		changed := []ResourceChangeRecord{connectionRecord(f.conn, "root.team", labels)}

		// Replace, put and delete each record a labels change when they change
		// a label.
		_, err := f.s.UpdateConnectionLabels(f.ctx, f.conn, map[string]string{"env": "staging"})
		require.NoError(t, err)
		require.Equal(t, changed, f.drain(t))

		_, err = f.s.PutConnectionLabels(f.ctx, f.conn, map[string]string{"team": "a"})
		require.NoError(t, err)
		require.Equal(t, changed, f.drain(t))

		_, err = f.s.DeleteConnectionLabels(f.ctx, f.conn, []string{"team"})
		require.NoError(t, err)
		require.Equal(t, changed, f.drain(t))

		// The same writes leaving the labels as they are record nothing.
		_, err = f.s.UpdateConnectionLabels(f.ctx, f.conn, map[string]string{"env": "staging"})
		require.NoError(t, err)
		_, err = f.s.PutConnectionLabels(f.ctx, f.conn, map[string]string{"env": "staging"})
		require.NoError(t, err)
		_, err = f.s.DeleteConnectionLabels(f.ctx, f.conn, []string{"absent"})
		require.NoError(t, err)
		require.Empty(t, f.drain(t))
	})

	t.Run("rename records spec and labels because the name is a label", func(t *testing.T) {
		f := newConnectionChangeFixture(t)

		// A new name changes the spec and the implicit name label.
		_, err := f.s.UpdateConnectionName(f.ctx, f.conn, "renamed")
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{
			connectionRecord(f.conn, "root.team", ResourceChangeAspectSpec|labels),
		}, f.drain(t))

		// Renaming to the current name changes nothing.
		_, err = f.s.UpdateConnectionName(f.ctx, f.conn, "renamed")
		require.NoError(t, err)
		require.Empty(t, f.drain(t))
	})

	t.Run("generation migration records labels only when they change", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		migrate := func(userLabels map[string]string) {
			t.Helper()
			_, err := f.s.UpdateConnectionForGenerationMigration(f.ctx, ConnectionGenerationMigrationUpdate{
				Id:                  f.conn,
				ConnectorId:         f.connectorId,
				ConnectorGeneration: 1,
				UserLabels:          userLabels,
			})
			require.NoError(t, err)
		}

		// Every migration rewrites the connection's generation, configuration
		// and setup state, so it records spec and state.
		rewritten := ResourceChangeAspectSpec | ResourceChangeAspectState

		// Migration hooks that change user labels change the effective labels.
		migrate(map[string]string{"env": "migrated"})
		require.Equal(t, []ResourceChangeRecord{
			connectionRecord(f.conn, "root.team", rewritten|labels),
		}, f.drain(t))

		// A migration that keeps the labels records only the rewrite.
		migrate(map[string]string{"env": "migrated"})
		require.Equal(t, []ResourceChangeRecord{
			connectionRecord(f.conn, "root.team", rewritten),
		}, f.drain(t))
	})

	t.Run("delete records deleted once", func(t *testing.T) {
		f := newConnectionChangeFixture(t)

		// Deleting a live connection records the deletion.
		require.NoError(t, f.s.DeleteConnection(f.ctx, f.conn))
		require.Equal(t, []ResourceChangeRecord{
			connectionRecord(f.conn, "root.team", ResourceChangeAspectDeleted),
		}, f.drain(t))

		// Deleting it again still succeeds, as before, but records nothing.
		require.NoError(t, f.s.DeleteConnection(f.ctx, f.conn))
		require.Empty(t, f.drain(t))

		// A connection that never existed is reported and records nothing.
		require.ErrorIs(t, f.s.DeleteConnection(f.ctx, apid.New(apid.PrefixConnection)), ErrNotFound)
		require.Empty(t, f.drain(t))
	})
}

// TestParentRelabelsRecordConnectionChanges checks namespace and connector
// relabels record a labels change for each connection whose effective labels
// changed, and nothing for the rest.
func TestParentRelabelsRecordConnectionChanges(t *testing.T) {
	t.Run("namespace relabel", func(t *testing.T) {
		f := newConnectionChangeFixture(t)

		// Relabel root.team and run the propagation its task would run.
		_, err := f.s.UpdateNamespaceLabels(f.ctx, "root.team", map[string]string{"tier": "pro"})
		require.NoError(t, err)
		f.drain(t)
		require.NoError(t, f.s.RefreshNamespaceLabelsCarryForward(f.ctx, "root.team"))

		// Both connections in root.team changed; the one in root.other did not.
		// The connector in root.team inherits the labels too, so it records a
		// change for the connector label subscriber.
		require.ElementsMatch(t, []ResourceChangeRecord{
			connectionRecord(f.conn, "root.team", ResourceChangeAspectLabels),
			connectionRecord(f.peer, "root.team", ResourceChangeAspectLabels),
			connectorRecord(f.connectorId, "root.team"),
		}, f.drain(t))

		// Running the propagation again finds nothing to correct.
		require.NoError(t, f.s.RefreshNamespaceLabelsCarryForward(f.ctx, "root.team"))
		require.Empty(t, f.drain(t))
	})

	t.Run("connector relabel", func(t *testing.T) {
		f := newConnectionChangeFixture(t)

		// Relabel the connector and run the propagation its task would run.
		_, err := f.s.UpdateConnectorLabels(f.ctx, f.connectorId, map[string]string{"type": "mail"})
		require.NoError(t, err)
		f.drain(t)
		require.NoError(t, f.s.RefreshConnectionsForConnector(f.ctx, f.connectorId))

		// Every connection on the connector changed, whatever its namespace.
		require.ElementsMatch(t, []ResourceChangeRecord{
			connectionRecord(f.conn, "root.team", ResourceChangeAspectLabels),
			connectionRecord(f.peer, "root.team", ResourceChangeAspectLabels),
			connectionRecord(f.other, "root.other", ResourceChangeAspectLabels),
		}, f.drain(t))
	})
}

// TestRolledBackConnectionWriteRecordsNothing checks a recorded change rolls
// back with the write it belongs to.
func TestRolledBackConnectionWriteRecordsNothing(t *testing.T) {
	f := newConnectionChangeFixture(t)
	errAbort := errors.New("abort")

	// A write records a change and then fails, rolling the transaction back.
	err := f.s.transactionWithResourceChanges(f.ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		if err := changes.recordChange(ResourceChangeKindConnection, f.conn, "root.team", ResourceChangeAspectState); err != nil {
			return err
		}
		return errAbort
	})
	require.ErrorIs(t, err, errAbort)

	// Neither the write nor its change remains.
	require.Empty(t, f.drain(t))
}

// TestUpdateOneAndRecordRejectsMultipleRows checks the shared conditional-write
// helper refuses an update that matched more than one row.
func TestUpdateOneAndRecordRejectsMultipleRows(t *testing.T) {
	f := newConnectionChangeFixture(t)

	// An update keyed by namespace matches both connections in root.team, which
	// the helper reports as a violation, rolling the write back.
	err := f.s.transactionWithResourceChanges(f.ctx, func(_ *sql.Tx, changes *resourceChangeRecorder) error {
		_, err := changes.updateOneAndRecord(
			f.s.sq.Update(ConnectionsTable).
				Set("state", ConnectionStateConfigured).
				Where(sq.Eq{"namespace": "root.team"}),
			resourceChangeTarget{Kind: ResourceChangeKindConnection, ResourceId: f.conn, Aspects: ResourceChangeAspectState})
		return err
	})
	require.ErrorIs(t, err, ErrViolation)

	// Nothing was recorded, and neither connection's state changed.
	require.Empty(t, f.drain(t))
	for _, id := range []apid.ID{f.conn, f.peer} {
		conn, err := f.s.GetConnection(f.ctx, id)
		require.NoError(t, err)
		require.Equal(t, ConnectionStateSetup, conn.State)
	}
}

// TestConcurrentLabelRestoreRecordsChange covers a label write that restores
// the labels a concurrent, still-uncommitted write is replacing. The restoring
// write must read the labels under a row lock, so it sees the other write's
// labels and records its own change; reading before the lock would compare two
// identical label sets and record nothing, leaving subscribers stale.
func TestConcurrentLabelRestoreRecordsChange(t *testing.T) {
	f := newConnectionChangeFixture(t)
	if f.s.cfg.GetProvider() != config.DatabaseProviderPostgres {
		t.Skip("SQLite fails a stale writer instead of letting it overwrite; this checks PostgreSQL row locking")
	}
	// The relabel, the restore, and the lock-wait probe each need a connection.
	f.s.db.SetMaxOpenConns(3)
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()

	// Another writer relabels env=prod to env=staging and holds its row lock
	// without committing.
	current, err := f.s.GetConnection(ctx, f.conn)
	require.NoError(t, err)
	staging := current.Labels.Copy()
	staging["env"] = "staging"
	relabelTx, err := f.s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer relabelTx.Rollback()
	_, err = f.s.sq.Update(ConnectionsTable).
		Set("labels", staging).
		Where(sq.Eq{"id": f.conn}).
		RunWith(relabelTx).
		ExecContext(ctx)
	require.NoError(t, err)

	// A request restores env=prod while the relabel is still open.
	restored := make(chan error, 1)
	go func() {
		_, err := f.s.UpdateConnectionLabels(ctx, f.conn, map[string]string{"env": "prod"})
		restored <- err
	}()

	// Wait until the restore is blocked on the relabel's row lock, then commit
	// the relabel so the restore proceeds against env=staging.
	require.Eventually(t, func() bool {
		var waiting int
		err := f.s.db.QueryRowContext(ctx,
			"select count(*) from pg_stat_activity where datname = current_database() and wait_event_type = 'Lock'",
		).Scan(&waiting)
		return err == nil && waiting > 0
	}, 5*time.Second, 10*time.Millisecond, "restore should wait for the relabel's row lock")
	require.NoError(t, relabelTx.Commit())
	require.NoError(t, <-restored)

	// The restore wins, and because it replaced env=staging it recorded a
	// labels change for the subscribers.
	stored, err := f.s.GetConnection(ctx, f.conn)
	require.NoError(t, err)
	require.Equal(t, "prod", stored.Labels["env"])
	require.Equal(t, []ResourceChangeRecord{
		connectionRecord(f.conn, "root.team", ResourceChangeAspectLabels),
	}, f.drain(t))
}
