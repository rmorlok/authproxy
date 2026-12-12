package database

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	apauthcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/stretchr/testify/require"
)

// withTestActor returns ctx carrying an authenticated request for a new actor,
// and that actor's id.
func withTestActor(ctx context.Context) (context.Context, apid.ID) {
	id := apid.New(apid.PrefixActor)
	auth := apauthcore.NewAuthenticatedRequestAuth(&apauthcore.Actor{Id: id})
	return auth.ContextWith(ctx), id
}

// claimAll claims every pending change in id order.
func claimAll(t *testing.T, ctx context.Context, db DB) []ResourceChange {
	t.Helper()
	claim, err := db.ClaimResourceChanges(ctx, 100, time.Minute)
	require.NoError(t, err)
	return claim.Changes
}

// TestResourceChangeActor checks changes are attributed to the actor on the
// write's context, and to nobody when there is none.
func TestResourceChangeActor(t *testing.T) {
	t.Run("a write with an actor records that actor", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		ctx, actorId := withTestActor(changeTestCtx(0))

		// The recorder picks the actor up from the transaction's context.
		mustRecordChanges(t, ctx, db.(*service), connectionChange("cxn_a", ResourceChangeAspectState))

		// The claimed change carries it.
		changes := claimAll(t, ctx, db)
		require.Len(t, changes, 1)
		require.Equal(t, actorId, changes[0].ActorId)
	})

	t.Run("a write without an actor stores NULL", func(t *testing.T) {
		_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
		ctx := changeTestCtx(0)

		// Background work has no authenticated request on its context.
		mustRecordChanges(t, ctx, db.(*service), connectionChange("cxn_a", ResourceChangeAspectState))

		// The column is NULL, not an empty string, and reads back as no actor.
		var nullActors int
		require.NoError(t, rawDb.QueryRow(fmt.Sprintf(
			`select count(*) from %s where actor_id is null`, ResourceChangesTable,
		)).Scan(&nullActors))
		require.Equal(t, 1, nullActors)
		changes := claimAll(t, ctx, db)
		require.Len(t, changes, 1)
		require.True(t, changes[0].ActorId.IsNil())
	})

	t.Run("an explicit actor is kept", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		ctx, _ := withTestActor(changeTestCtx(0))
		initiator := apid.New(apid.PrefixActor)

		// A caller that knows the initiating actor, such as a task carrying it in
		// its payload, names it instead of the context's actor.
		change := connectionChange("cxn_a", ResourceChangeAspectState)
		change.ActorId = initiator
		mustRecordChanges(t, ctx, db.(*service), change)

		changes := claimAll(t, ctx, db)
		require.Len(t, changes, 1)
		require.Equal(t, initiator, changes[0].ActorId)
	})

	t.Run("a connection write is attributed to its actor", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		ctx, actorId := withTestActor(f.ctx)

		// A state change made on behalf of an actor records that actor.
		require.NoError(t, f.s.SetConnectionState(ctx, f.conn, ConnectionStateConfigured))
		changes := claimAll(t, ctx, f.s)
		require.Len(t, changes, 1)
		require.Equal(t, f.conn, changes[0].ResourceId)
		require.Equal(t, actorId, changes[0].ActorId)
	})

	t.Run("a rolled-back write records no actor", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		ctx, _ := withTestActor(changeTestCtx(0))

		// The change and its actor roll back with the failed write.
		err := db.(*service).transactionWithResourceChanges(ctx, func(_ *sql.Tx, changes *resourceChangeRecorder) error {
			if err := changes.Record(connectionChange("cxn_a", ResourceChangeAspectState)); err != nil {
				return err
			}
			return sql.ErrTxDone
		})
		require.Error(t, err)
		require.Empty(t, claimAll(t, ctx, db))
	})
}
