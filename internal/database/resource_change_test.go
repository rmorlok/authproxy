package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/stretchr/testify/require"
)

// changeTestNow has sub-microsecond digits so that timestamps that are not
// normalized for storage fail on every platform.
var changeTestNow = time.Date(2026, 11, 28, 9, 0, 0, 123456789, time.UTC)

// changeTestCtx returns a context whose clock is offset from changeTestNow.
func changeTestCtx(offset time.Duration) context.Context {
	return apctx.WithFixedClock(context.Background(), changeTestNow.Add(offset))
}

// connectionChange builds a connection change record for tests.
func connectionChange(id apid.ID, aspects ResourceChangeAspects) ResourceChangeRecord {
	return ResourceChangeRecord{
		Kind:       ResourceChangeKindConnection,
		ResourceId: id,
		Namespace:  "root.team",
		Aspects:    aspects,
	}
}

// mustRecordChanges records changes in one committed transaction.
func mustRecordChanges(t *testing.T, ctx context.Context, s *service, changes ...ResourceChangeRecord) {
	t.Helper()
	err := s.transactionWithResourceChanges(ctx, func(_ *sql.Tx, recorder *resourceChangeRecorder) error {
		for _, change := range changes {
			if err := recorder.Record(change); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
}

// claimedIds returns the resource ids of a claim's changes, in claim order.
func claimedIds(claim *ResourceChangeClaim) []apid.ID {
	ids := make([]apid.ID, 0, len(claim.Changes))
	for _, change := range claim.Changes {
		ids = append(ids, change.ResourceId)
	}
	return ids
}

func TestRecordResourceChange(t *testing.T) {
	t.Run("a recorded change reads back as stored", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)
		ctx := changeTestCtx(0)

		// Record one change with several aspects, then claim it back.
		mustRecordChanges(t, ctx, s, connectionChange("cxn_one", ResourceChangeAspectState|ResourceChangeAspectLabels))
		claim, err := db.ClaimResourceChanges(ctx, 10, time.Minute)
		require.NoError(t, err)

		// Every field round-trips, with the time normalized to stored precision.
		require.Len(t, claim.Changes, 1)
		change := claim.Changes[0]
		require.NotZero(t, change.Id)
		require.Equal(t, ResourceChangeKindConnection, change.Kind)
		require.Equal(t, apid.ID("cxn_one"), change.ResourceId)
		require.Equal(t, "root.team", change.Namespace)
		require.Equal(t, ResourceChangeAspectState|ResourceChangeAspectLabels, change.Aspects)
		require.True(t, changeTestNow.Truncate(time.Microsecond).Equal(change.CreatedAt))
	})

	t.Run("a change keyed by path has no resource id", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)
		ctx := changeTestCtx(0)

		// Namespaces are identified by their path alone.
		mustRecordChanges(t, ctx, s, ResourceChangeRecord{
			Kind:      ResourceChangeKindNamespace,
			Namespace: "root.team",
			Aspects:   ResourceChangeAspectLabels,
		})
		claim, err := db.ClaimResourceChanges(ctx, 10, time.Minute)
		require.NoError(t, err)
		require.Len(t, claim.Changes, 1)
		require.Equal(t, apid.ID(""), claim.Changes[0].ResourceId)
	})

	t.Run("invalid changes are rejected and roll back the write", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)
		ctx := changeTestCtx(0)

		invalid := map[string]ResourceChangeRecord{
			"missing kind":      {Namespace: "root", Aspects: ResourceChangeAspectState},
			"missing namespace": {Kind: ResourceChangeKindConnection, Aspects: ResourceChangeAspectState},
			"no aspects":        {Kind: ResourceChangeKindConnection, Namespace: "root"},
			"undefined aspect":  {Kind: ResourceChangeKindConnection, Namespace: "root", Aspects: 1 << 20},
		}
		for name, change := range invalid {
			// A valid change recorded first in the same transaction is rolled
			// back with the invalid one.
			err := s.transactionWithResourceChanges(ctx, func(_ *sql.Tx, recorder *resourceChangeRecorder) error {
				if err := recorder.Record(connectionChange("cxn_valid", ResourceChangeAspectState)); err != nil {
					return err
				}
				return recorder.Record(change)
			})
			require.ErrorIs(t, err, ErrInvalidResourceChange, name)
		}

		// Nothing was left behind.
		backlog, err := db.CountPendingResourceChanges(ctx)
		require.NoError(t, err)
		require.Zero(t, backlog.Pending)
	})
}

func TestResourceChangesCommittedHook(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	s := db.(*service)
	ctx := changeTestCtx(0)

	var calls atomic.Int32
	db.SetResourceChangesCommittedHook(func() { calls.Add(1) })

	// A committed transaction that recorded changes calls the hook once.
	mustRecordChanges(t, ctx, s,
		connectionChange("cxn_one", ResourceChangeAspectState),
		connectionChange("cxn_two", ResourceChangeAspectState),
	)
	require.EqualValues(t, 1, calls.Load())

	// A committed transaction that recorded nothing doesn't call it.
	require.NoError(t, s.transactionWithResourceChanges(ctx, func(*sql.Tx, *resourceChangeRecorder) error { return nil }))
	require.EqualValues(t, 1, calls.Load())

	// A rolled-back transaction doesn't call it, and its change is discarded.
	failure := errors.New("write failed")
	err := s.transactionWithResourceChanges(ctx, func(_ *sql.Tx, recorder *resourceChangeRecorder) error {
		require.NoError(t, recorder.Record(connectionChange("cxn_three", ResourceChangeAspectState)))
		return failure
	})
	require.ErrorIs(t, err, failure)
	require.EqualValues(t, 1, calls.Load())

	// A panicking write rolls back and re-panics without calling the hook.
	require.Panics(t, func() {
		_ = s.transactionWithResourceChanges(ctx, func(_ *sql.Tx, recorder *resourceChangeRecorder) error {
			require.NoError(t, recorder.Record(connectionChange("cxn_four", ResourceChangeAspectState)))
			panic("boom")
		})
	})
	require.EqualValues(t, 1, calls.Load())

	// Only the committed changes are in the outbox.
	backlog, err := db.CountPendingResourceChanges(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, backlog.Pending)

	// Removing the hook stops further calls.
	db.SetResourceChangesCommittedHook(nil)
	mustRecordChanges(t, ctx, s, connectionChange("cxn_five", ResourceChangeAspectState))
	require.EqualValues(t, 1, calls.Load())
}

func TestClaimResourceChanges(t *testing.T) {
	t.Run("claims follow id order up to the limit", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)
		ctx := changeTestCtx(0)

		// Three changes recorded in order are claimed two at a time.
		mustRecordChanges(t, ctx, s, connectionChange("cxn_a", ResourceChangeAspectState))
		mustRecordChanges(t, ctx, s, connectionChange("cxn_b", ResourceChangeAspectState))
		mustRecordChanges(t, ctx, s, connectionChange("cxn_c", ResourceChangeAspectState))

		first, err := db.ClaimResourceChanges(ctx, 2, time.Minute)
		require.NoError(t, err)
		require.Equal(t, []apid.ID{"cxn_a", "cxn_b"}, claimedIds(first))
		require.True(t, changeTestNow.Truncate(time.Microsecond).Add(time.Minute).Equal(first.ClaimedUntil))

		// A second claim skips the leased rows and gets the remainder under a
		// different token.
		second, err := db.ClaimResourceChanges(ctx, 2, time.Minute)
		require.NoError(t, err)
		require.Equal(t, []apid.ID{"cxn_c"}, claimedIds(second))
		require.NotEqual(t, first.Token, second.Token)

		// With everything leased, a claim is empty.
		third, err := db.ClaimResourceChanges(ctx, 2, time.Minute)
		require.NoError(t, err)
		require.Empty(t, third.Changes)
	})

	t.Run("a lapsed lease is claimed again", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)

		// A relay claims a change and then stops without marking it.
		mustRecordChanges(t, changeTestCtx(0), s, connectionChange("cxn_a", ResourceChangeAspectState))
		crashed, err := db.ClaimResourceChanges(changeTestCtx(0), 10, time.Minute)
		require.NoError(t, err)
		require.Len(t, crashed.Changes, 1)

		// Before the lease lapses nobody else can claim it.
		early, err := db.ClaimResourceChanges(changeTestCtx(59*time.Second), 10, time.Minute)
		require.NoError(t, err)
		require.Empty(t, early.Changes)

		// Once it lapses, another relay claims the same row.
		recovered, err := db.ClaimResourceChanges(changeTestCtx(time.Minute), 10, time.Minute)
		require.NoError(t, err)
		require.Len(t, recovered.Changes, 1)
		require.Equal(t, crashed.Changes[0].Id, recovered.Changes[0].Id)
	})

	t.Run("published changes are not claimed", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)
		ctx := changeTestCtx(0)

		// A change that was claimed and published stays published, even after
		// its lease would have lapsed.
		mustRecordChanges(t, ctx, s, connectionChange("cxn_a", ResourceChangeAspectState))
		claim, err := db.ClaimResourceChanges(ctx, 10, time.Minute)
		require.NoError(t, err)
		marked, err := db.MarkResourceChangesPublished(ctx, claim)
		require.NoError(t, err)
		require.EqualValues(t, 1, marked)

		later, err := db.ClaimResourceChanges(changeTestCtx(time.Hour), 10, time.Minute)
		require.NoError(t, err)
		require.Empty(t, later.Changes)
	})

	t.Run("a lower id published later is still claimed", func(t *testing.T) {
		_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
		s := db.(*service)
		ctx := changeTestCtx(0)

		// A higher id is recorded and published first.
		mustRecordChanges(t, ctx, s, connectionChange("cxn_high", ResourceChangeAspectState))
		claim, err := db.ClaimResourceChanges(ctx, 10, time.Minute)
		require.NoError(t, err)
		_, err = db.MarkResourceChangesPublished(ctx, claim)
		require.NoError(t, err)
		highId := claim.Changes[0].Id

		// A row with a lower id then appears, as when an earlier transaction
		// commits late on PostgreSQL.
		_, err = rawDb.Exec(fmt.Sprintf(
			`insert into resource_changes (id, resource_kind, resource_id, namespace, aspects, created_at)
			 values (%d, 'connection', 'cxn_low', 'root.team', %d, '%s')`,
			highId-100, ResourceChangeAspectState, changeTestNow.Format("2006-01-02 15:04:05.999999-07:00"),
		))
		require.NoError(t, err)

		// Claims select by publication state, not by id after the last one, so
		// the late row is not skipped.
		late, err := db.ClaimResourceChanges(ctx, 10, time.Minute)
		require.NoError(t, err)
		require.Equal(t, []apid.ID{"cxn_low"}, claimedIds(late))
	})

	t.Run("limit and lease must be positive", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		ctx := changeTestCtx(0)

		_, err := db.ClaimResourceChanges(ctx, 0, time.Minute)
		require.Error(t, err)
		_, err = db.ClaimResourceChanges(ctx, 10, 0)
		require.Error(t, err)
	})
}

func TestMarkResourceChangesPublished(t *testing.T) {
	t.Run("a relay that lost its claim cannot mark the reclaimed rows", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)

		// A slow relay's lease lapses and another relay reclaims the change.
		mustRecordChanges(t, changeTestCtx(0), s, connectionChange("cxn_a", ResourceChangeAspectState))
		slow, err := db.ClaimResourceChanges(changeTestCtx(0), 10, time.Minute)
		require.NoError(t, err)
		current, err := db.ClaimResourceChanges(changeTestCtx(2*time.Minute), 10, time.Minute)
		require.NoError(t, err)
		require.Len(t, current.Changes, 1)

		// The slow relay marks nothing, so it can tell its claim was lost.
		marked, err := db.MarkResourceChangesPublished(changeTestCtx(2*time.Minute), slow)
		require.NoError(t, err)
		require.Zero(t, marked)

		// The current holder marks the row.
		marked, err = db.MarkResourceChangesPublished(changeTestCtx(2*time.Minute), current)
		require.NoError(t, err)
		require.EqualValues(t, 1, marked)
	})

	t.Run("a lapsed claim nobody took can still be marked", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)

		// The dispatch happened, so marking after the lease is still correct
		// while no other relay holds the rows.
		mustRecordChanges(t, changeTestCtx(0), s, connectionChange("cxn_a", ResourceChangeAspectState))
		claim, err := db.ClaimResourceChanges(changeTestCtx(0), 10, time.Minute)
		require.NoError(t, err)
		marked, err := db.MarkResourceChangesPublished(changeTestCtx(5*time.Minute), claim)
		require.NoError(t, err)
		require.EqualValues(t, 1, marked)

		// Marking the same claim again changes nothing.
		marked, err = db.MarkResourceChangesPublished(changeTestCtx(5*time.Minute), claim)
		require.NoError(t, err)
		require.Zero(t, marked)
	})

	t.Run("an empty claim marks nothing", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		ctx := changeTestCtx(0)

		marked, err := db.MarkResourceChangesPublished(ctx, nil)
		require.NoError(t, err)
		require.Zero(t, marked)

		empty, err := db.ClaimResourceChanges(ctx, 10, time.Minute)
		require.NoError(t, err)
		marked, err = db.MarkResourceChangesPublished(ctx, empty)
		require.NoError(t, err)
		require.Zero(t, marked)
	})
}

func TestPurgeAndCountResourceChanges(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	s := db.(*service)

	// An empty outbox has no backlog.
	backlog, err := db.CountPendingResourceChanges(changeTestCtx(0))
	require.NoError(t, err)
	require.Zero(t, backlog.Pending)
	require.Nil(t, backlog.OldestCreatedAt)

	// One change is published at the start; two more stay pending, recorded an
	// hour and two hours later.
	mustRecordChanges(t, changeTestCtx(0), s, connectionChange("cxn_published", ResourceChangeAspectState))
	claim, err := db.ClaimResourceChanges(changeTestCtx(0), 10, time.Minute)
	require.NoError(t, err)
	_, err = db.MarkResourceChangesPublished(changeTestCtx(0), claim)
	require.NoError(t, err)
	mustRecordChanges(t, changeTestCtx(time.Hour), s, connectionChange("cxn_old", ResourceChangeAspectState))
	mustRecordChanges(t, changeTestCtx(2*time.Hour), s, connectionChange("cxn_new", ResourceChangeAspectState))

	// The backlog counts only the pending changes and reports the older one.
	backlog, err = db.CountPendingResourceChanges(changeTestCtx(3 * time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 2, backlog.Pending)
	require.NotNil(t, backlog.OldestCreatedAt)
	require.True(t, changeTestNow.Truncate(time.Microsecond).Add(time.Hour).Equal(*backlog.OldestCreatedAt))

	// A cutoff at the publication time keeps the published row.
	purged, err := db.PurgePublishedResourceChanges(changeTestCtx(0), changeTestNow)
	require.NoError(t, err)
	require.Zero(t, purged)

	// A later cutoff removes it but never touches pending rows, however old.
	purged, err = db.PurgePublishedResourceChanges(changeTestCtx(0), changeTestNow.Add(24*time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 1, purged)

	backlog, err = db.CountPendingResourceChanges(changeTestCtx(3 * time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 2, backlog.Pending)
}
