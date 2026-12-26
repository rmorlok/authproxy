package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/apredis"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/stretchr/testify/require"
)

// relayChanges drains the outbox through r's relay and runs every subscriber
// task it queued, as a worker would. It returns the changes delivered.
func (r *toolSetReconcileTest) relayChanges(t *testing.T) []ResourceChange {
	t.Helper()
	before := len(*r.enqueued)
	require.NoError(t, r.service.newChangeRelay().drain(r.ctx))

	mux := asynq.NewServeMux()
	r.service.registry.registerTasks(mux)
	var delivered []ResourceChange
	for _, task := range (*r.enqueued)[before:] {
		if !strings.HasPrefix(task.Type(), resourceChangeTaskTypePrefix) {
			continue
		}
		var c ResourceChange
		require.NoError(t, json.Unmarshal(task.Payload(), &c))
		delivered = append(delivered, c)
		require.NoError(t, mux.ProcessTask(r.ctx, task))
	}
	return delivered
}

// TestRelayDeliversConnectionChangesToToolSets covers ToolSets reacting to
// connection changes through the outbox, with no direct trigger.
func TestRelayDeliversConnectionChangesToToolSets(t *testing.T) {
	t.Run("a late connection installs once setup completes", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
		r.relayChanges(t)

		// Creating a matching connection in setup records a pending binding.
		connection := r.connection(t, "root.team_a", "owner", database.ConnectionStateSetup, map[string]string{"provider": "calendar"})
		delivered := r.relayChanges(t)
		require.Len(t, delivered, 1)
		require.Equal(t, connection.Id, delivered[0].ResourceId)
		require.Equal(t, AspectCreated|AspectLabels, delivered[0].Aspects)
		pending, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.NoError(t, err)
		require.Nil(t, pending.AppliedGeneration)

		// Completing setup installs it.
		require.NoError(t, r.db.SetConnectionState(r.ctx, connection.Id, database.ConnectionStateConfigured))
		require.Len(t, r.relayChanges(t), 1)
		installed, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.NoError(t, err)
		require.Equal(t, uint64(1), *installed.AppliedGeneration)

		// Nothing is left to deliver, and an idle drain queues nothing.
		require.Empty(t, r.relayChanges(t))
	})

	t.Run("a namespace relabel reaches ToolSets without the sweep", func(t *testing.T) {
		r := newToolSetReconcileTest(t)

		// The ToolSet selects connections by a label inherited from their namespace.
		created, err := r.service.CreateToolSet(r.ctx, &toolsetschema.ToolSet{
			TypeMeta: meta.NewTypeMeta(toolsetschema.ToolSetKind),
			Metadata: meta.ObjectMeta{Namespace: "root.team_a", Name: "pro-tools"},
			Spec: toolsetschema.ToolSetSpec{
				ConnectionSelector: &toolsetschema.ConnectionSelector{MatchLabels: map[string]string{"apxy/ns/tier": "pro"}},
				Release:            toolsetschema.ToolSetReleaseSpec{DesiredState: toolsetschema.ToolSetReleaseStatePrimary},
				Definition: toolsetschema.ToolSetDefinition{Source: toolsetschema.ToolSetSource{
					Explicit: &toolsetschema.ExplicitSource{Tools: []toolsetschema.ToolTemplate{toolTemplate("list")}},
				}},
			},
		})
		require.NoError(t, err)
		connection := r.connection(t, "root.team_a", "owner", database.ConnectionStateConfigured, map[string]string{})
		r.relayChanges(t)
		_, err = r.db.GetToolSetBindingForConnection(r.ctx, created.GetId(), connection.Id)
		require.ErrorIs(t, err, database.ErrNotFound)

		// Relabel the namespace. Its change reaches the namespace label
		// subscriber, which refreshes the connection's inherited labels.
		_, err = r.service.UpdateNamespaceLabels(r.ctx, "root.team_a", map[string]string{"tier": "pro"})
		require.NoError(t, err)
		require.Contains(t, r.relayChanges(t), ResourceChange{
			Kind: ResourceKindNamespace, Namespace: "root.team_a", Aspects: AspectLabels,
		})

		// The connection's inherited-label change reaches the ToolSet subscriber,
		// which installs the binding.
		require.Contains(t, r.relayChanges(t), ResourceChange{
			Kind: ResourceKindConnection, ResourceId: connection.Id, Namespace: "root.team_a", Aspects: AspectLabels,
		})
		binding, err := r.db.GetToolSetBindingForConnection(r.ctx, created.GetId(), connection.Id)
		require.NoError(t, err)
		require.Equal(t, uint64(1), *binding.AppliedGeneration)
	})
}

// newRelayTest builds a relay over a real database whose subscribers and queue
// a test controls, with a short row lease so a failed batch can be claimed
// again quickly.
func newRelayTest(t *testing.T, subscribers ...ChangeSubscriber) (*changeRelay, *fakeQueue, database.DB) {
	t.Helper()
	_, db := database.MustApplyBlankTestDbConfig(t, nil)
	ac, queue := newFakeQueue(t)
	registry, err := newChangeRegistry(ac, aplog.NewNoopLogger(), subscribers...)
	require.NoError(t, err)
	relay := &changeRelay{
		db:           db,
		registry:     registry,
		logger:       aplog.NewNoopLogger(),
		pollInterval: 10 * time.Millisecond,
		rowLease:     50 * time.Millisecond,
		batchSize:    relayBatchSize,
	}
	return relay, queue, db
}

// createConnectionChanges records changes by writing connections directly.
func createConnectionChanges(t *testing.T, db database.DB, ids ...apid.ID) {
	t.Helper()
	for i, id := range ids {
		require.NoError(t, db.CreateConnection(context.Background(), &database.Connection{
			Id:                  id,
			Namespace:           "root",
			Name:                scommon.ResourceName(fmt.Sprintf("connection-%d", i)),
			State:               database.ConnectionStateSetup,
			ConnectorId:         apid.New(apid.PrefixConnector),
			ConnectorGeneration: 1,
		}))
	}
}

func TestChangeRelayDrain(t *testing.T) {
	t.Run("changes to one resource are merged", func(t *testing.T) {
		sub := &fakeSubscriber{name: "connections", kind: ResourceKindConnection}
		relay, queue, db := newRelayTest(t, sub)
		ctx := context.Background()
		id := apid.New(apid.PrefixConnection)
		createConnectionChanges(t, db, id)
		require.NoError(t, db.SetConnectionState(ctx, id, database.ConnectionStateConfigured))

		// Two rows for the connection dispatch once, with their aspects combined.
		require.NoError(t, relay.drain(ctx))
		queued := queue.take()
		require.Len(t, queued, 1)
		var c ResourceChange
		require.NoError(t, json.Unmarshal(queued[0].Payload(), &c))
		require.Equal(t, AspectCreated|AspectLabels|AspectState, c.Aspects)

		// The batch was marked, so nothing is pending.
		backlog, err := db.CountPendingResourceChanges(ctx)
		require.NoError(t, err)
		require.Zero(t, backlog.Pending)
	})

	t.Run("a failed dispatch is redelivered and deduplicated", func(t *testing.T) {
		first := &fakeSubscriber{name: "first", kind: ResourceKindConnection}
		second := &fakeSubscriber{name: "second", kind: ResourceKindConnection}
		relay, queue, db := newRelayTest(t, first, second)
		ctx := context.Background()
		createConnectionChanges(t, db, apid.New(apid.PrefixConnection))

		// Redis rejects the second subscriber's task, so the drain fails and the
		// batch stays pending; the first subscriber's task was queued.
		queue.fail["core:resource_change:second"] = errors.New("redis down")
		require.ErrorContains(t, relay.drain(ctx), "redis down")
		require.Len(t, queue.take(), 1)
		backlog, err := db.CountPendingResourceChanges(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(1), backlog.Pending)

		// While the row lease holds, the batch isn't claimed again.
		delete(queue.fail, "core:resource_change:second")
		require.NoError(t, relay.drain(ctx))
		require.Empty(t, queue.take())

		// Once it lapses, the batch is redelivered: the second subscriber gets
		// its task, the first is deduplicated by task id, and the batch is marked.
		time.Sleep(2 * relay.rowLease)
		require.NoError(t, relay.drain(ctx))
		queued := queue.take()
		require.Len(t, queued, 1)
		require.Equal(t, "core:resource_change:second", queued[0].Type())
		backlog, err = db.CountPendingResourceChanges(ctx)
		require.NoError(t, err)
		require.Zero(t, backlog.Pending)
	})

	t.Run("drains until a claim is empty", func(t *testing.T) {
		sub := &fakeSubscriber{name: "connections", kind: ResourceKindConnection}
		relay, queue, db := newRelayTest(t, sub)
		relay.batchSize = 2
		createConnectionChanges(t, db,
			apid.New(apid.PrefixConnection), apid.New(apid.PrefixConnection), apid.New(apid.PrefixConnection))

		// Three connections across batches of two are all delivered in one drain.
		require.NoError(t, relay.drain(context.Background()))
		require.Len(t, queue.take(), 3)
	})
}

func TestChangeRelayRun(t *testing.T) {
	sub := &fakeSubscriber{name: "connections", kind: ResourceKindConnection}
	relay, queue, db := newRelayTest(t, sub)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- relay.Run(ctx) }()

	// A change committed while the relay runs is delivered by its poll.
	createConnectionChanges(t, db, apid.New(apid.PrefixConnection))
	require.Eventually(t, func() bool {
		backlog, err := db.CountPendingResourceChanges(context.Background())
		return err == nil && backlog.Pending == 0
	}, 5*time.Second, 10*time.Millisecond)

	// Cancelling the context stops the relay without an error.
	cancel()
	require.NoError(t, <-done)
	require.Len(t, queue.take(), 1)
}

func TestChangeRelayWakeUp(t *testing.T) {
	r := newToolSetReconcileTest(t)
	relay := r.service.newChangeRelay()

	// With an hour between polls, only a wake-up can deliver a change in time.
	relay.pollInterval = time.Hour
	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan error, 1)
	go func() { done <- relay.Run(ctx) }()
	pending := func() int64 {
		backlog, err := r.db.CountPendingResourceChanges(r.ctx)
		require.NoError(t, err)
		return backlog.Pending
	}
	require.Eventually(t, func() bool { return pending() == 0 }, 2*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond) // let the relay settle into its wait

	// Committing a change publishes a wake-up, and the relay delivers it.
	r.connection(t, "root.team_a", "owner", database.ConnectionStateSetup, map[string]string{})
	require.Eventually(t, func() bool { return pending() == 0 }, 2*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, <-done)
}

func TestChangeRelayNotifiesEventReaders(t *testing.T) {
	sub := &fakeSubscriber{name: "connections", kind: ResourceKindConnection}
	relay, _, db := newRelayTest(t, sub)
	_, redis := apredis.MustApplyTestConfig(nil)
	relay.r = redis

	// Receive confirms the subscription before anything is published.
	pubsub := redis.Subscribe(t.Context(), iface.ResourceEventsPublishedChannel)
	defer pubsub.Close()
	_, err := pubsub.Receive(t.Context())
	require.NoError(t, err)
	messages := pubsub.Channel()

	// A drain that finds nothing sends nothing.
	require.NoError(t, relay.drain(t.Context()))
	select {
	case <-messages:
		t.Fatal("an idle drain notified readers")
	case <-time.After(50 * time.Millisecond):
	}

	// A published batch sends a message, and its events are already visible.
	id := apid.New(apid.PrefixConnection)
	createConnectionChanges(t, db, id)
	require.NoError(t, relay.drain(t.Context()))
	select {
	case <-messages:
	case <-time.After(5 * time.Second):
		t.Fatal("readers were not notified")
	}
	bounds, err := db.GetResourceEventBounds(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(1), bounds.Head)

	// Changes are still published when Redis can't be reached.
	require.NoError(t, redis.Close())
	require.NoError(t, db.SetConnectionState(t.Context(), id, database.ConnectionStateConfigured))
	require.NoError(t, relay.drain(t.Context()))
	backlog, err := db.CountPendingResourceChanges(t.Context())
	require.NoError(t, err)
	require.Zero(t, backlog.Pending)
}

func TestMergeResourceChanges(t *testing.T) {
	conn := apid.New(apid.PrefixConnection)
	early := apid.New(apid.PrefixActor)
	late := apid.New(apid.PrefixActor)
	row := func(id int64, kind ResourceKind, resourceId apid.ID, ns string, aspects ChangeAspects, actor apid.ID) database.ResourceChange {
		return database.ResourceChange{Id: id, ResourceChangeRecord: database.ResourceChangeRecord{
			Kind: kind, ResourceId: resourceId, Namespace: ns, Aspects: aspects, ActorId: actor,
		}}
	}

	merged := mergeResourceChanges([]database.ResourceChange{
		row(1, ResourceKindConnection, conn, "root", AspectState, early),
		row(2, ResourceKindNamespace, "", "root.a", AspectLabels, apid.Nil),
		row(3, ResourceKindConnection, conn, "root", AspectLabels, late),
		row(4, ResourceKindNamespace, "", "root.b", AspectLabels, apid.Nil),
		row(5, ResourceKindConnection, conn, "root", AspectState, apid.Nil),
	})

	// The connection's rows merge in first-seen order, keyed by its newest row,
	// attributed to the newest row that named an actor.
	require.Len(t, merged, 3)
	require.Equal(t, conn, merged[0].change.ResourceId)
	require.Equal(t, AspectState|AspectLabels, merged[0].change.Aspects)
	require.Equal(t, int64(5), merged[0].highestId)
	require.Equal(t, late, merged[0].change.ActorId)

	// Namespaces have no id, so they are told apart by path.
	require.Equal(t, "root.a", merged[1].change.Namespace)
	require.Equal(t, "root.b", merged[2].change.Namespace)
}

func TestNextRelayBackoff(t *testing.T) {
	// Backoff starts at the minimum, doubles, and stops at the maximum.
	require.Equal(t, relayMinBackoff, nextRelayBackoff(0))
	require.Equal(t, 2*relayMinBackoff, nextRelayBackoff(relayMinBackoff))
	require.Equal(t, relayMaxBackoff, nextRelayBackoff(relayMaxBackoff))
}
