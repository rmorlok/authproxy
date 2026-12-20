package database

import (
	"context"
	"database/sql"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/sqlh"
	"github.com/stretchr/testify/require"
	clock "k8s.io/utils/clock/testing"
)

// TestConnectionCredentialRetention covers rotation, connection deletion, and
// retention on both providers, including credentials on a live connection.
func TestConnectionCredentialRetention(t *testing.T) {
	_, db, rawDB := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ctx := apctx.WithFixedClock(context.Background(), start)
	connection := standaloneToolConnectionForTest(t, ctx, db, "root")
	other := standaloneToolConnectionForTest(t, ctx, db, "root")

	// Rotate both credentials one day after the first submission.
	submit := func(ctx context.Context, connectionID apid.ID) apid.ID {
		t.Helper()
		cred, err := db.InsertApiKeyCredential(ctx, connectionID, encfield.EncryptedField{
			ID: "dek_test", Data: "encrypted",
		}, nil, nil)
		require.NoError(t, err)
		return cred.Id
	}
	first := submit(ctx, connection.Id)
	otherFirst := submit(ctx, other.Id)
	rotatedAt := start.Add(24 * time.Hour)
	rotationCtx := apctx.WithFixedClock(ctx, rotatedAt)
	second := submit(rotationCtx, connection.Id)
	otherSecond := submit(rotationCtx, other.Id)

	// Deletion retires the current credential without refreshing the timestamp
	// of a credential already retired by rotation.
	deletedAt := rotatedAt.Add(24 * time.Hour)
	deleteCtx := apctx.WithFixedClock(ctx, deletedAt)
	require.NoError(t, db.DeleteConnection(deleteCtx, connection.Id))
	_, err := db.GetActiveApiKeyCredential(ctx, connection.Id)
	require.ErrorIs(t, err, ErrNotFound)

	credentialDeletedAt := func(id apid.ID) (*time.Time, error) {
		var deletedAt *time.Time
		err := s.sq.Select("deleted_at").
			From(ConnectionCredentialsTable).
			Where(sq.Eq{"id": id}).
			RunWith(rawDB).
			QueryRowContext(ctx).
			Scan(&deletedAt)
		return deletedAt, err
	}
	firstDeletedAt, err := credentialDeletedAt(first)
	require.NoError(t, err)
	require.NotNil(t, firstDeletedAt)
	require.True(t, rotatedAt.Equal(*firstDeletedAt))
	secondDeletedAt, err := credentialDeletedAt(second)
	require.NoError(t, err)
	require.NotNil(t, secondDeletedAt)
	require.True(t, deletedAt.Equal(*secondDeletedAt))

	// A cutoff between rotation and deletion keeps newer tombstones and
	// removes old ones even while their connection is live.
	purged, err := db.PurgeSoftDeletedRecords(ctx, rotatedAt.Add(time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 2, purged)
	_, err = credentialDeletedAt(first)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = credentialDeletedAt(otherFirst)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = credentialDeletedAt(second)
	require.NoError(t, err)

	// After the deletion ages out, only the unrelated live credential remains.
	purged, err = db.PurgeSoftDeletedRecords(ctx, deletedAt.Add(time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 2, purged)
	require.Equal(t, 1, sqlh.MustCount(rawDB, "SELECT COUNT(*) FROM connections"))
	require.Equal(t, 1, sqlh.MustCount(rawDB, "SELECT COUNT(*) FROM connection_credentials"))
	remaining, err := db.GetActiveApiKeyCredential(ctx, other.Id)
	require.NoError(t, err)
	require.Equal(t, otherSecond, remaining.Id)

	// A stale submit for the purged connection cannot create an orphan.
	cred, err := db.InsertApiKeyCredential(ctx, connection.Id, encfield.EncryptedField{
		ID: "dek_test", Data: "encrypted",
	}, nil, nil)
	require.ErrorIs(t, err, ErrNotFound)
	require.Nil(t, cred)
	require.Equal(t, 1, sqlh.MustCount(rawDB, "SELECT COUNT(*) FROM connection_credentials"))
}

// deleteConnectionClock pauses the second clock read, when DeleteConnection is
// recording the outbox change and holds an uncommitted write on the parent row.
type deleteConnectionClock struct {
	*clock.FakeClock
	ctx    context.Context
	locked chan struct{}
	resume chan struct{}
	reads  int
}

// Now returns the fixed test time after the caller has released the deletion.
func (c *deleteConnectionClock) Now() time.Time {
	c.reads++
	if c.reads == 2 {
		close(c.locked)
		select {
		case <-c.resume:
		case <-c.ctx.Done():
		}
	}
	return c.FakeClock.Now()
}

// TestCredentialInsertWaitsForConnectionDeletion overlaps a first credential
// write with a deleting parent, so only the parent lock can order the writes.
func TestCredentialInsertWaitsForConnectionDeletion(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	connection := standaloneToolConnectionForTest(t, context.Background(), db, "root")

	err := writeDuringConnectionDeletion(t, db.(*service), connection.Id, func(ctx context.Context) error {
		_, err := db.InsertApiKeyCredential(ctx, connection.Id, encfield.EncryptedField{
			ID: "dek_test", Data: "encrypted",
		}, nil, nil)
		return err
	})

	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, 0, sqlh.MustCount(db.(*service).db, "SELECT COUNT(*) FROM connection_credentials"))
}

// writeDuringConnectionDeletion starts a write while DeleteConnection holds
// the parent's write lock. It waits for the write to contend with deletion,
// then lets deletion commit and returns the competing write's result.
func writeDuringConnectionDeletion(t *testing.T, db *service, connectionId apid.ID, write func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Give each writer a connection and leave one for PostgreSQL's lock probe.
	db.db.SetMaxOpenConns(3)

	// Hold deletion open after it has locked the parent but before it commits.
	deleteClock := &deleteConnectionClock{
		FakeClock: clock.NewFakeClock(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)),
		ctx:       ctx,
		locked:    make(chan struct{}),
		resume:    make(chan struct{}),
	}
	deleted := make(chan error, 1)
	go func() { deleted <- db.DeleteConnection(apctx.WithClock(ctx, deleteClock), connectionId) }()
	select {
	case <-deleteClock.locked:
	case err := <-deleted:
		t.Fatalf("deletion finished before the parent was locked: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for deletion to lock the parent")
	}

	// PostgreSQL exposes lock waits directly. SQLite's second connection
	// stays busy on its writer lock.
	written := make(chan error, 1)
	go func() { written <- write(ctx) }()
	require.Eventually(t, func() bool {
		if db.cfg.GetProvider() == config.DatabaseProviderPostgres {
			var waiting int
			err := db.db.QueryRowContext(ctx,
				"SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'",
			).Scan(&waiting)
			return err == nil && waiting > 0
		}
		return db.db.Stats().InUse == 2
	}, 3*time.Second, 10*time.Millisecond, "write should wait for connection deletion")

	// Give deletion priority once the two writes overlap.
	close(deleteClock.resume)
	require.NoError(t, <-deleted)
	return <-written
}
