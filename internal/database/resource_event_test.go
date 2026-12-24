package database

import (
	"context"
	"fmt"
	"testing"
	"time"

	apauthcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/stretchr/testify/require"
)

// allEventGrants covers every event, for tests that aren't about permissions.
var allEventGrants = []apauthcore.ResourceGrant{{NamespaceMatcher: "root.**"}}

// publishAll claims every pending change at ctx and marks it published,
// which copies it into the event stream.
func publishAll(t *testing.T, ctx context.Context, db DB) {
	t.Helper()
	claim, err := db.ClaimResourceChanges(ctx, 1000, time.Minute)
	require.NoError(t, err)
	_, err = db.MarkResourceChangesPublished(ctx, claim)
	require.NoError(t, err)
}

// listAllEvents returns every retained event in sequence order.
func listAllEvents(t *testing.T, db DB) []ResourceEvent {
	t.Helper()
	events, err := db.ListResourceEvents(context.Background(), ResourceEventQuery{Limit: MaxResourceEventListLimit, Grants: allEventGrants})
	require.NoError(t, err)
	return events
}

// eventSequencesAndIds summarizes events as sequence and resource id pairs.
func eventSequencesAndIds(events []ResourceEvent) map[int64]apid.ID {
	result := make(map[int64]apid.ID, len(events))
	for _, event := range events {
		result[event.Sequence] = event.ResourceId
	}
	return result
}

func TestPublishCopiesResourceEvents(t *testing.T) {
	t.Run("each published change becomes one event in outbox order", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)

		// An empty stream has no head and nothing missing.
		bounds, err := db.GetResourceEventBounds(context.Background())
		require.NoError(t, err)
		require.Equal(t, ResourceEventBounds{Head: 0, Oldest: 1}, *bounds)

		// Three changes recorded together are published a minute later.
		mustRecordChanges(t, changeTestCtx(0), s,
			connectionChange("cxn_a", ResourceChangeAspectCreated|ResourceChangeAspectLabels),
			connectionChange("cxn_b", ResourceChangeAspectState),
			ResourceChangeRecord{Kind: ResourceChangeKindNamespace, Namespace: "root.team", Aspects: ResourceChangeAspectLabels, ActorId: "act_someone"},
		)
		publishAll(t, changeTestCtx(time.Minute), db)

		// They get sequences 1 to 3 in the order they were recorded, with every
		// field copied and both timestamps at stored precision.
		events := listAllEvents(t, db)
		require.Len(t, events, 3)
		require.Equal(t, map[int64]apid.ID{1: "cxn_a", 2: "cxn_b", 3: ""}, eventSequencesAndIds(events))
		require.Equal(t, connectionChange("cxn_a", ResourceChangeAspectCreated|ResourceChangeAspectLabels), events[0].ResourceChangeRecord)
		require.Equal(t, ResourceChangeKindNamespace, events[2].Kind)
		require.Equal(t, apid.ID("act_someone"), events[2].ActorId)
		require.True(t, changeTestNow.Truncate(time.Microsecond).Equal(events[0].OccurredAt))
		require.True(t, changeTestNow.Add(time.Minute).Truncate(time.Microsecond).Equal(events[0].PublishedAt))

		// The bounds cover all three.
		bounds, err = db.GetResourceEventBounds(context.Background())
		require.NoError(t, err)
		require.Equal(t, ResourceEventBounds{Head: 3, Oldest: 1}, *bounds)
	})

	t.Run("a lost claim copies nothing and the reclaiming relay copies once", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)

		// A slow relay's lease lapses and another relay reclaims the change.
		mustRecordChanges(t, changeTestCtx(0), s, connectionChange("cxn_a", ResourceChangeAspectState))
		slow, err := db.ClaimResourceChanges(changeTestCtx(0), 10, time.Minute)
		require.NoError(t, err)
		current, err := db.ClaimResourceChanges(changeTestCtx(2*time.Minute), 10, time.Minute)
		require.NoError(t, err)

		// The slow relay's mark copies nothing, and takes no sequence numbers.
		_, err = db.MarkResourceChangesPublished(changeTestCtx(2*time.Minute), slow)
		require.NoError(t, err)
		require.Empty(t, listAllEvents(t, db))

		// The current holder copies the change, and marking its claim again,
		// as a retried relay would, copies nothing more.
		for range 2 {
			_, err = db.MarkResourceChangesPublished(changeTestCtx(2*time.Minute), current)
			require.NoError(t, err)
		}
		require.Equal(t, map[int64]apid.ID{1: "cxn_a"}, eventSequencesAndIds(listAllEvents(t, db)))
	})

	t.Run("later batches continue the sequence", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		s := db.(*service)

		// Two batches published separately are numbered without a gap.
		mustRecordChanges(t, changeTestCtx(0), s, connectionChange("cxn_a", ResourceChangeAspectState))
		publishAll(t, changeTestCtx(0), db)
		mustRecordChanges(t, changeTestCtx(time.Second), s,
			connectionChange("cxn_b", ResourceChangeAspectState),
			connectionChange("cxn_c", ResourceChangeAspectState),
		)
		publishAll(t, changeTestCtx(time.Second), db)

		require.Equal(t, map[int64]apid.ID{1: "cxn_a", 2: "cxn_b", 3: "cxn_c"}, eventSequencesAndIds(listAllEvents(t, db)))
	})
}

func TestListResourceEvents(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	s := db.(*service)
	ctx := context.Background()

	// Five events, sequences 1 to 5.
	for _, id := range []apid.ID{"cxn_1", "cxn_2", "cxn_3", "cxn_4", "cxn_5"} {
		mustRecordChanges(t, changeTestCtx(0), s, connectionChange(id, ResourceChangeAspectState))
	}
	publishAll(t, changeTestCtx(0), db)

	// A window returns only events after After and up to Through.
	events, err := db.ListResourceEvents(ctx, ResourceEventQuery{After: 1, Through: 3, Limit: 10, Grants: allEventGrants})
	require.NoError(t, err)
	require.Equal(t, map[int64]apid.ID{2: "cxn_2", 3: "cxn_3"}, eventSequencesAndIds(events))

	// Limit caps the page from the low end of the window.
	events, err = db.ListResourceEvents(ctx, ResourceEventQuery{After: 3, Limit: 1, Grants: allEventGrants})
	require.NoError(t, err)
	require.Equal(t, map[int64]apid.ID{4: "cxn_4"}, eventSequencesAndIds(events))

	// Reading past the head returns nothing.
	events, err = db.ListResourceEvents(ctx, ResourceEventQuery{After: 5, Limit: 10, Grants: allEventGrants})
	require.NoError(t, err)
	require.Empty(t, events)

	// Out-of-range limits and negative positions are rejected.
	_, err = db.ListResourceEvents(ctx, ResourceEventQuery{Limit: 0})
	require.Error(t, err)
	_, err = db.ListResourceEvents(ctx, ResourceEventQuery{Limit: MaxResourceEventListLimit + 1})
	require.Error(t, err)
	_, err = db.ListResourceEvents(ctx, ResourceEventQuery{After: -1, Limit: 1})
	require.Error(t, err)
}

func TestPurgeResourceEvents(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	s := db.(*service)
	ctx := context.Background()

	// Two events are published at the start and one two hours later.
	mustRecordChanges(t, changeTestCtx(0), s,
		connectionChange("cxn_a", ResourceChangeAspectState),
		connectionChange("cxn_b", ResourceChangeAspectState),
	)
	publishAll(t, changeTestCtx(0), db)
	mustRecordChanges(t, changeTestCtx(2*time.Hour), s, connectionChange("cxn_c", ResourceChangeAspectState))
	publishAll(t, changeTestCtx(2*time.Hour), db)

	// A cutoff at the first publication keeps everything.
	purged, err := db.PurgeResourceEvents(ctx, changeTestNow.Truncate(time.Microsecond))
	require.NoError(t, err)
	require.Zero(t, purged)

	// A cutoff between the two publications removes the older prefix, and the
	// bounds report where the retained stream now starts.
	purged, err = db.PurgeResourceEvents(ctx, changeTestNow.Add(time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 2, purged)
	require.Equal(t, map[int64]apid.ID{3: "cxn_c"}, eventSequencesAndIds(listAllEvents(t, db)))
	bounds, err := db.GetResourceEventBounds(ctx)
	require.NoError(t, err)
	require.Equal(t, ResourceEventBounds{Head: 3, Oldest: 3}, *bounds)

	// Purging everything keeps the head, so the next event is still 4 and a
	// reader positioned at 3 has missed nothing.
	purged, err = db.PurgeResourceEvents(ctx, changeTestNow.Add(3*time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 1, purged)
	bounds, err = db.GetResourceEventBounds(ctx)
	require.NoError(t, err)
	require.Equal(t, ResourceEventBounds{Head: 3, Oldest: 4}, *bounds)
	mustRecordChanges(t, changeTestCtx(4*time.Hour), s, connectionChange("cxn_d", ResourceChangeAspectState))
	publishAll(t, changeTestCtx(4*time.Hour), db)
	require.Equal(t, map[int64]apid.ID{4: "cxn_d"}, eventSequencesAndIds(listAllEvents(t, db)))
}

func TestResourceEventSequencesBecomeVisibleInOrder(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	s := db.(*service)
	if s.cfg.GetProvider() != config.DatabaseProviderPostgres {
		t.Skip("PostgreSQL concurrent publishers; SQLite serializes writers")
	}
	ctx, cancel := context.WithTimeout(changeTestCtx(0), 10*time.Second)
	defer cancel()
	// The open transaction, the waiting publisher and the test's reads each
	// need a connection.
	s.db.SetMaxOpenConns(4)

	// Two relays hold separate claims, as during a lock handover.
	mustRecordChanges(t, ctx, s, connectionChange("cxn_first", ResourceChangeAspectState))
	first, err := db.ClaimResourceChanges(ctx, 1, time.Minute)
	require.NoError(t, err)
	mustRecordChanges(t, ctx, s, connectionChange("cxn_second", ResourceChangeAspectState))
	second, err := db.ClaimResourceChanges(ctx, 1, time.Minute)
	require.NoError(t, err)

	// The first relay numbers its batch but hasn't committed yet.
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = s.publishResourceChangesTx(ctx, tx, first, changeTestNow)
	require.NoError(t, err)

	// The second relay's publish waits on the counter row instead of taking a
	// number that could become visible before the first relay's.
	done := make(chan error, 1)
	go func() {
		_, err := db.MarkResourceChangesPublished(ctx, second)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("second publish finished while the first held the counter: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	// Readers see neither event, and the head hasn't moved.
	require.Empty(t, listAllEvents(t, db))
	bounds, err := db.GetResourceEventBounds(ctx)
	require.NoError(t, err)
	require.Zero(t, bounds.Head)

	// Once the first commits, the second proceeds with the next number, so
	// the stream reads in commit order with no gap.
	require.NoError(t, tx.Commit())
	require.NoError(t, <-done)
	require.Equal(t, map[int64]apid.ID{1: "cxn_first", 2: "cxn_second"}, eventSequencesAndIds(listAllEvents(t, db)))
}

// TestListResourceEventsMatchesPermissionChecks compares the SQL filter with
// the in-memory permission check for every combination of a set of actor
// permissions and request restrictions.
func TestListResourceEventsMatchesPermissionChecks(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	s := db.(*service)
	ctx := context.Background()

	// Every namespace gets events for two connections and one for the namespace
	// itself, which has no id. The sibling namespaces would match a grant on
	// root.team_a if "_" were a wildcard or case were ignored.
	var changes []ResourceChangeRecord
	for _, ns := range []string{"root", "root.team_a", "root.team_a.sub", "root.team_a.sub.deep", "root.teamXa.sub", "root.Team_a.sub", "root.team_ab", "root.b"} {
		for _, id := range []apid.ID{"cxn_1", "cxn_2"} {
			changes = append(changes, ResourceChangeRecord{Kind: ResourceChangeKindConnection, ResourceId: id, Namespace: ns, Aspects: ResourceChangeAspectState})
		}
		changes = append(changes, ResourceChangeRecord{Kind: ResourceChangeKindNamespace, Namespace: ns, Aspects: ResourceChangeAspectLabels})
	}
	mustRecordChanges(t, changeTestCtx(0), s, changes...)
	publishAll(t, changeTestCtx(0), db)
	events := listAllEvents(t, db)
	require.Len(t, events, len(changes))

	permission := func(ns string, ids ...string) aschema.Permission {
		return aschema.Permission{Namespace: ns, Resources: []string{"resource-events"}, ResourceIds: ids, Verbs: []string{"list"}}
	}
	candidates := []aschema.Permission{
		aschema.AllPermissions()[0],
		permission("root"),
		permission("root.team_a.**"),
		permission("root.team_a.sub"),
		permission("root.{{labels.team}}.**", "cxn_1"),
		permission("root.{{labels.missing}}"),
		permission("root.**", "cxn_2"),
		permission("root.team_a.sub.**", "cxn_1", "cxn_2"),
		permission("root.b", "cxn_other"),
		{Namespace: "root.**", Resources: []string{"connections"}, Verbs: []string{"list"}},
	}

	// Every set of up to two candidates, starting with the empty set, which for
	// a restriction means the actor's permissions apply unchanged.
	sets := [][]aschema.Permission{nil}
	for i := range candidates {
		sets = append(sets, []aschema.Permission{candidates[i]})
		for j := i + 1; j < len(candidates); j++ {
			sets = append(sets, []aschema.Permission{candidates[i], candidates[j]})
		}
	}

	for _, actorNamespace := range []string{"root", "root.team_a"} {
		for _, permissions := range sets {
			for _, restrictions := range sets {
				ra := apauthcore.NewAuthenticatedRequestAuthWithPermissions(&apauthcore.Actor{
					Namespace:   actorNamespace,
					Labels:      map[string]string{"team": "team_a"},
					Permissions: permissions,
				}, restrictions)

				// An event without an id needs a grant that isn't limited to ids.
				// Allows passes an empty id for any grant, so ask about an id that
				// no permission lists instead.
				var expected []int64
				for _, event := range events {
					id := string(event.ResourceId)
					if id == "" {
						id = "unlisted"
					}
					if ra.Allows(event.Namespace, "resource-events", "list", id) {
						expected = append(expected, event.Sequence)
					}
				}

				listed, err := db.ListResourceEvents(ctx, ResourceEventQuery{
					Limit:  MaxResourceEventListLimit,
					Grants: ra.GetResourceGrants("resource-events", "list"),
				})
				require.NoError(t, err)
				var actual []int64
				for _, event := range listed {
					actual = append(actual, event.Sequence)
				}
				require.Equal(t, expected, actual, "actor in %s with %v restricted to %v", actorNamespace, permissions, restrictions)
			}
		}
	}

	// A query without grants fails closed.
	listed, err := db.ListResourceEvents(ctx, ResourceEventQuery{Limit: 10})
	require.NoError(t, err)
	require.Empty(t, listed)
}

// TestListResourceEventsManyGrants lists with permission sets large enough to
// exceed SQLite's expression depth limit of 1000 if each grant added a level.
func TestListResourceEventsManyGrants(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	s := db.(*service)
	ctx := context.Background()

	permission := func(ns string, ids ...string) aschema.Permission {
		return aschema.Permission{Namespace: ns, Resources: []string{"resource-events"}, ResourceIds: ids, Verbs: []string{"list"}}
	}

	// The last namespace and id are the ones each set must still reach, and
	// the event outside them must stay hidden.
	mustRecordChanges(t, changeTestCtx(0), s,
		ResourceChangeRecord{Kind: ResourceChangeKindConnection, ResourceId: "cxn_31", Namespace: "root.ns31", Aspects: ResourceChangeAspectState},
		ResourceChangeRecord{Kind: ResourceChangeKindConnection, ResourceId: "cxn_31", Namespace: "root.other", Aspects: ResourceChangeAspectState},
	)
	publishAll(t, changeTestCtx(0), db)

	requireOnlyFirstEvent := func(t *testing.T, ra *apauthcore.RequestAuth) {
		t.Helper()
		events, err := db.ListResourceEvents(ctx, ResourceEventQuery{
			Limit:  10,
			Grants: ra.GetResourceGrants("resource-events", "list"),
		})
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.Equal(t, "root.ns31", events[0].Namespace)
	}

	t.Run("restrictions multiply the actor's permissions", func(t *testing.T) {
		// 32 permissions and 32 restrictions overlap in 1,024 ways.
		var permissions, restrictions []aschema.Permission
		var ids []string
		for i := range 32 {
			ids = append(ids, fmt.Sprintf("cxn_%d", i))
			permissions = append(permissions, permission("root.**", ids[i]))
		}
		for i := range 32 {
			restrictions = append(restrictions, permission(fmt.Sprintf("root.ns%d", i), ids...))
		}
		requireOnlyFirstEvent(t, apauthcore.NewAuthenticatedRequestAuthWithPermissions(
			&apauthcore.Actor{Namespace: "root", Permissions: permissions}, restrictions))
	})

	t.Run("many distinct namespaces", func(t *testing.T) {
		// Distinct namespaces can't be merged, so the query needs every one.
		var permissions []aschema.Permission
		for i := range 1000 {
			permissions = append(permissions, permission(fmt.Sprintf("root.ns%d.**", i)))
		}
		requireOnlyFirstEvent(t, apauthcore.NewAuthenticatedRequestAuth(
			&apauthcore.Actor{Namespace: "root", Permissions: permissions}))
	})
}
