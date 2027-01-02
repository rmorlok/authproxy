package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	mocklog "github.com/rmorlok/authproxy/internal/aplog/mock"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/stretchr/testify/require"
)

// TestFinalizeDestroyConnectorV1 checks that a surviving connection in another
// namespace blocks archival until its credentials have been retired locally.
func TestFinalizeDestroyConnectorV1(t *testing.T) {
	_, db := database.MustApplyBlankTestDbConfig(t, nil)
	logger, logs := mocklog.NewTestLogger(t)
	svc := &service{db: db, logger: logger}
	now := time.Date(2026, 12, 20, 12, 0, 0, 123456789, time.UTC)
	ctx := apctx.WithFixedClock(t.Context(), now)
	id := apid.New(apid.PrefixConnector)
	other := apid.New(apid.PrefixConnector)
	require.NoError(t, db.EnsureNamespaceByPath(ctx, "root.child"))
	upsertConnectorGeneration(t, db, id, 1, database.ConnectorGenerationStatePrimary)
	upsertConnectorGeneration(t, db, id, 2, database.ConnectorGenerationStatePrimary)
	upsertConnectorGeneration(t, db, id, 3, database.ConnectorGenerationStateDraft)
	upsertConnectorGeneration(t, db, other, 1, database.ConnectorGenerationStatePrimary)

	// One connection still needs forcing. Disconnect-all would skip the other
	// because it is already disconnected, despite the surviving credentials.
	survivor := &database.Connection{
		Id: apid.New(apid.PrefixConnection), Namespace: "root.child",
		ConnectorId: id, ConnectorGeneration: 1, State: database.ConnectionStateDisconnected,
	}
	require.NoError(t, db.CreateConnection(ctx, survivor))
	pending := &database.Connection{
		Id: apid.New(apid.PrefixConnection), Namespace: "root",
		ConnectorId: id, ConnectorGeneration: 2, State: database.ConnectionStateDisconnecting,
	}
	require.NoError(t, db.CreateConnection(ctx, pending))
	unrelated := &database.Connection{
		Id: apid.New(apid.PrefixConnection), Namespace: "root.child",
		ConnectorId: other, ConnectorGeneration: 1, State: database.ConnectionStateConfigured,
	}
	require.NoError(t, db.CreateConnection(ctx, unrelated))
	secret := encfield.EncryptedField{ID: "dek_test", Data: "encrypted"}
	_, err := db.InsertApiKeyCredential(ctx, survivor.Id, secret, nil, nil)
	require.NoError(t, err)
	_, err = db.InsertOAuth2Token(ctx, pending.Id, nil, secret, secret, nil, database.OAuth2RefreshTokenExpiry{}, "", "", nil)
	require.NoError(t, err)

	// A timeout cannot bypass preparation or change an unrelated connector.
	done, err := svc.finalizeConnectorDestroy(ctx, id, logger)
	require.ErrorIs(t, err, database.ErrProtected)
	require.False(t, done)
	_, err = db.GetActiveApiKeyCredential(ctx, survivor.Id)
	require.NoError(t, err)
	_, err = db.GetOAuth2Token(ctx, pending.Id)
	require.NoError(t, err)

	// Retire both connections and their dependents before archiving generations.
	require.NoError(t, db.PrepareConnectorDestroy(ctx, id))
	done, err = svc.finalizeConnectorDestroy(ctx, id, logger)
	require.NoError(t, err)
	require.False(t, done)
	_, err = db.GetActiveApiKeyCredential(ctx, survivor.Id)
	require.ErrorIs(t, err, database.ErrNotFound)
	_, err = db.GetOAuth2Token(ctx, pending.Id)
	require.ErrorIs(t, err, database.ErrNotFound)
	require.Len(t, logs.Logs, 1)
	counts := map[string]int64{}
	for _, attr := range logs.Logs[0].Attrs {
		if attr.Key == "forced_connections" || attr.Key == "already_disconnected" {
			counts[attr.Key] = attr.Value.Int64()
		}
	}
	require.EqualValues(t, 1, counts["forced_connections"])
	require.EqualValues(t, 1, counts["already_disconnected"])

	// A lost final activity result must not refresh the original tombstones.
	done, err = svc.finalizeConnectorDestroy(ctx, id, logger)
	require.NoError(t, err)
	require.True(t, done)
	done, err = svc.finalizeConnectorDestroy(apctx.WithFixedClock(ctx, now.Add(time.Hour)), id, logger)
	require.NoError(t, err)
	require.True(t, done)
	// A queued destroy can also arrive after a namespace parent has already
	// finished cleanup. Verify the tombstone without reopening the connector.
	deleted, err := svc.prepareDestroyConnectorV1(ctx, id)
	require.NoError(t, err)
	require.True(t, deleted)
	require.Len(t, logs.Logs, 1)
	generations := db.ListConnectorGenerationsBuilder().ForId(id).IncludeDeleted().FetchPage(ctx)
	require.NoError(t, generations.Error)
	require.Len(t, generations.Results, 3)
	for _, generation := range generations.Results {
		require.Equal(t, database.ConnectorStateDestroyed, generation.State)
		require.Equal(t, database.ConnectorGenerationStateArchived, generation.GenerationState)
		require.NotNil(t, generation.DeletedAt)
		require.True(t, now.Truncate(time.Microsecond).Equal(*generation.DeletedAt))
	}
	connections := db.ListConnectionsBuilder().ForConnectorId(id).IncludeDeleted().FetchPage(ctx)
	require.NoError(t, connections.Error)
	require.Len(t, connections.Results, 2)
	for _, connection := range connections.Results {
		require.Equal(t, database.ConnectionStateDisconnected, connection.State)
		require.NotNil(t, connection.DeletedAt)
	}
	_, err = db.GetConnection(ctx, unrelated.Id)
	require.NoError(t, err)
}

// TestFinalizeDestroyConnectorV1MultiplePages verifies each new pass sees all
// rows that shifted to the front of the list when the previous page retired.
func TestFinalizeDestroyConnectorV1MultiplePages(t *testing.T) {
	ctx := t.Context()
	_, db := database.MustApplyBlankTestDbConfig(t, nil)
	logger, _ := mocklog.NewTestLogger(t)
	svc := &service{db: db, logger: logger}
	id := apid.New(apid.PrefixConnector)

	// Create one more active generation and connection than a pass can retire.
	for generation := uint64(1); generation <= destroyConnectorBatchSize+1; generation++ {
		upsertConnectorGeneration(t, db, id, generation, database.ConnectorGenerationStatePrimary)
		require.NoError(t, db.CreateConnection(ctx, &database.Connection{
			Id: apid.New(apid.PrefixConnection), Namespace: "root",
			ConnectorId: id, ConnectorGeneration: generation, State: database.ConnectionStateConfigured,
		}))
	}
	require.NoError(t, db.PrepareConnectorDestroy(ctx, id))

	// One survivor still needs its definition. No generation can be archived.
	done, err := svc.finalizeConnectorDestroy(ctx, id, logger)
	require.NoError(t, err)
	require.False(t, done)
	live := db.ListConnectionsBuilder().ForConnectorId(id).FetchPage(ctx)
	require.NoError(t, live.Error)
	require.Len(t, live.Results, 1)
	archived := db.ListConnectorGenerationsBuilder().ForId(id).ForState(database.ConnectorGenerationStateArchived).FetchPage(ctx)
	require.NoError(t, archived.Error)
	require.Empty(t, archived.Results)

	// The second connection pass and the first generation pass leave the
	// connector visible in destroying until the last generation retires.
	for range 2 {
		done, err = svc.finalizeConnectorDestroy(ctx, id, logger)
		require.NoError(t, err)
		require.False(t, done)
	}
	active := db.ListConnectorGenerationsBuilder().ForId(id).ForState(database.ConnectorGenerationStateActive).FetchPage(ctx)
	require.NoError(t, active.Error)
	require.Len(t, active.Results, 1)
	require.Equal(t, database.ConnectorStateDestroying, active.Results[0].State)
	done, err = svc.finalizeConnectorDestroy(ctx, id, logger)
	require.NoError(t, err)
	require.True(t, done)
	_, err = db.NewestConnectorGenerationForId(ctx, id)
	require.ErrorIs(t, err, database.ErrNotFound)
}

// failingDestroyDeleteDB simulates losing database availability between the
// disconnected state transition and retirement of the connection.
type failingDestroyDeleteDB struct {
	database.DB
	err error
}

// DeleteConnection fails before the soft-delete transaction can begin.
func (db failingDestroyDeleteDB) DeleteConnection(context.Context, apid.ID) error {
	return db.err
}

// TestFinalizeDestroyConnectorV1RetriesLocalFailure exercises retry after a
// partial local cleanup, with no remote provider left to call.
func TestFinalizeDestroyConnectorV1RetriesLocalFailure(t *testing.T) {
	ctx := t.Context()
	_, db := database.MustApplyBlankTestDbConfig(t, nil)
	logger, _ := mocklog.NewTestLogger(t)
	unavailable := errors.New("database unavailable")
	svc := &service{db: failingDestroyDeleteDB{db, unavailable}, logger: logger}
	id := apid.New(apid.PrefixConnector)
	upsertConnectorGeneration(t, db, id, 1, database.ConnectorGenerationStatePrimary)
	conn := &database.Connection{
		Id: apid.New(apid.PrefixConnection), Namespace: "root",
		ConnectorId: id, ConnectorGeneration: 1, State: database.ConnectionStateConfigured,
	}
	require.NoError(t, db.CreateConnection(ctx, conn))
	require.NoError(t, db.PrepareConnectorDestroy(ctx, id))

	// Losing the delete leaves a disconnected survivor and readable definition.
	done, err := svc.finalizeConnectorDestroy(ctx, id, logger)
	require.ErrorIs(t, err, unavailable)
	require.False(t, done)
	live, err := db.GetConnection(ctx, conn.Id)
	require.NoError(t, err)
	require.Equal(t, database.ConnectionStateDisconnected, live.State)
	generation, err := db.GetConnectorGeneration(ctx, id, 1)
	require.NoError(t, err)
	require.Equal(t, database.ConnectorGenerationStateActive, generation.GenerationState)

	// Retry against a healthy database and verify that the failed page drains.
	svc.db = db
	done, err = svc.finalizeConnectorDestroy(ctx, id, logger)
	require.NoError(t, err)
	require.False(t, done)
	done, err = svc.finalizeConnectorDestroy(ctx, id, logger)
	require.NoError(t, err)
	require.True(t, done)
}
