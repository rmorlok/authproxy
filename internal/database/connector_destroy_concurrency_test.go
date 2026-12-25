package database

import (
	"context"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/stretchr/testify/require"
	clock "k8s.io/utils/clock/testing"
)

// TestPrepareConnectorDestroyConcurrentWrites proves that a competing write
// either commits in time for preparation to see it or observes the closed
// connector and leaves no new work behind.
func TestPrepareConnectorDestroyConcurrentWrites(t *testing.T) {
	for _, order := range []struct {
		name         string
		prepareFirst bool
	}{
		{"prepare first", true},
		{"write first", false},
	} {
		t.Run(order.name, func(t *testing.T) {
			_, database := MustApplyBlankTestDbConfig(t, nil)
			db := database.(*service)
			ctx := apctx.WithFixedClock(context.Background(), changeTestNow)

			t.Run("connection pinned to a past generation", func(t *testing.T) {
				// Pin to an active generation which preparation itself won't update.
				id := apid.New(apid.PrefixConnector)
				for _, generation := range []uint64{1, 2} {
					cv := testConnectorWithDefinition(id, "root", "", generation)
					cv.GenerationState = ConnectorGenerationStatePrimary
					require.NoError(t, db.UpsertConnectorGeneration(ctx, cv))
				}

				// Only a connection admitted before preparation may survive for cleanup.
				conn := &Connection{
					Id:                  apid.New(apid.PrefixConnection),
					Namespace:           "root",
					State:               ConnectionStateSetup,
					ConnectorId:         id,
					ConnectorGeneration: 1,
				}
				raceConnectorPreparation(t, ctx, db, id, order.prepareFirst, func(ctx context.Context) error {
					return db.CreateConnection(ctx, conn)
				})
				stored, err := db.GetConnection(ctx, conn.Id)
				if order.prepareFirst {
					require.ErrorIs(t, err, ErrNotFound)
				} else {
					require.NoError(t, err)
					require.Equal(t, conn.ConnectorGeneration, stored.ConnectorGeneration)
				}
			})

			t.Run("new draft", func(t *testing.T) {
				// Extend an existing connector while preparation is retiring its generations.
				id := apid.New(apid.PrefixConnector)
				primary := testConnectorWithDefinition(id, "root", "", 1)
				primary.GenerationState = ConnectorGenerationStatePrimary
				require.NoError(t, db.UpsertConnectorGeneration(ctx, primary))
				raceConnectorPreparation(t, ctx, db, id, order.prepareFirst, func(ctx context.Context) error {
					return db.UpsertConnectorGeneration(ctx, testConnectorWithDefinition(id, "root", "", 2))
				})

				// A draft committed first must be included in the archive step.
				draft, err := db.GetConnectorGeneration(ctx, id, 2)
				if order.prepareFirst {
					require.ErrorIs(t, err, ErrNotFound)
				} else {
					require.NoError(t, err)
					require.Equal(t, ConnectorGenerationStateArchived, draft.GenerationState)
				}
			})

			t.Run("promotion", func(t *testing.T) {
				// Race promotion of an existing draft against preparation.
				id := apid.New(apid.PrefixConnector)
				require.NoError(t, db.UpsertConnectorGeneration(ctx, testConnectorWithDefinition(id, "root", "", 1)))
				raceConnectorPreparation(t, ctx, db, id, order.prepareFirst, func(ctx context.Context) error {
					return db.SetConnectorGenerationState(ctx, id, 1, ConnectorGenerationStatePrimary)
				})

				// Preparation archives a draft but demotes a newly committed primary to active.
				stored, err := db.GetConnectorGeneration(ctx, id, 1)
				require.NoError(t, err)
				if order.prepareFirst {
					require.Equal(t, ConnectorGenerationStateArchived, stored.GenerationState)
				} else {
					require.Equal(t, ConnectorGenerationStateActive, stored.GenerationState)
				}
			})
		})
	}
}

// TestConnectorProvisioningWaitsForConnectionAdmission covers the interval
// before a connector has a row to lock. Provisioning must not allow destruction
// to finish while an earlier connection insert is still invisible.
func TestConnectorProvisioningWaitsForConnectionAdmission(t *testing.T) {
	_, database := MustApplyBlankTestDbConfig(t, nil)
	db := database.(*service)
	ctx := apctx.WithFixedClock(context.Background(), changeTestNow)

	// Hold admission open for a connector ID that has never been provisioned.
	id := apid.New(apid.PrefixConnector)
	conn := &Connection{
		Id:                  apid.New(apid.PrefixConnection),
		Namespace:           "root",
		State:               ConnectionStateSetup,
		ConnectorId:         id,
		ConnectorGeneration: 1,
	}
	admit := func(ctx context.Context) error { return db.CreateConnection(ctx, conn) }
	provision := func(ctx context.Context) error {
		return db.UpsertConnectorGeneration(ctx, testConnectorWithDefinition(id, "root", "", 1))
	}
	require.NoError(t, raceConnectorWrites(t, ctx, db, admit, provision))

	// Preparation archives the sole draft. The connection alone blocks deletion.
	require.NoError(t, db.PrepareConnectorDestroy(ctx, id))
	require.ErrorIs(t, db.FinalizeConnectorDestroy(ctx, id), ErrConnectorNotRetired)
	require.NoError(t, db.DeleteConnection(ctx, conn.Id))
	require.NoError(t, db.FinalizeConnectorDestroy(ctx, id))

	// In the opposite order admission must reread a newly provisioned
	// connector after waiting, including the labels that just committed.
	id = apid.New(apid.PrefixConnector)
	conn.Id, conn.ConnectorId = apid.New(apid.PrefixConnection), id
	cv := testConnectorWithDefinition(id, "root", "", 1)
	cv.Labels = Labels{"type": "new"}
	require.NoError(t, raceConnectorWrites(t, ctx, db, func(ctx context.Context) error {
		return db.UpsertConnectorGeneration(ctx, cv)
	}, admit))
	stored, err := db.GetConnection(ctx, conn.Id)
	require.NoError(t, err)
	require.Equal(t, "new", stored.Labels["apxy/cxr/type"])
}

// raceConnectorPreparation expects preparation to succeed in either order.
// Only a writer that loses the race should fail.
func raceConnectorPreparation(
	t *testing.T, ctx context.Context, db *service, id apid.ID, prepareFirst bool, write func(context.Context) error,
) {
	t.Helper()
	prepare := func(ctx context.Context) error { return db.PrepareConnectorDestroy(ctx, id) }
	if prepareFirst {
		require.ErrorIs(t, raceConnectorWrites(t, ctx, db, prepare, write), ErrConnectorDestroying)
	} else {
		require.NoError(t, raceConnectorWrites(t, ctx, db, write, prepare))
	}
}

// raceConnectorWrites holds the first transaction open until the second waits
// on the same connector ID. It requires the first write to commit and returns
// the outcome of the second write.
func raceConnectorWrites(
	t *testing.T, ctx context.Context, db *service, first, second func(context.Context) error,
) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	db.db.SetMaxOpenConns(3) // two writers and a PostgreSQL lock probe

	// Each operation's second clock read happens after locking the connector
	// but before commit, so pause just the first transaction at that point.
	pause := &deleteConnectionClock{
		FakeClock: clock.NewFakeClock(changeTestNow),
		ctx:       ctx,
		locked:    make(chan struct{}),
		resume:    make(chan struct{}),
	}
	firstDone := make(chan error, 1)
	go func() { firstDone <- first(apctx.WithClock(ctx, pause)) }()
	select {
	case <-pause.locked:
	case err := <-firstDone:
		t.Fatalf("first write finished before taking the connector lock: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for the first connector write")
	}

	// Check contention with a provider-specific probe before allowing a commit.
	secondDone := make(chan error, 1)
	go func() { secondDone <- second(ctx) }()
	require.Eventually(t, func() bool {
		if db.cfg.GetProvider() == config.DatabaseProviderSqlite {
			return db.db.Stats().InUse == 2
		}
		var waiting int
		err := db.db.QueryRowContext(ctx,
			"SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'",
		).Scan(&waiting)
		return err == nil && waiting > 0
	}, 3*time.Second, 10*time.Millisecond, "the second write must wait for the first")

	// Release the first writer so the waiter can act on its committed state.
	close(pause.resume)
	require.NoError(t, <-firstDone)
	return <-secondDone
}
