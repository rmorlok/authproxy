package core

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/hibiken/asynq"
	mockAsynq "github.com/rmorlok/authproxy/internal/apasynq/mock"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/stretchr/testify/require"
)

// fakeSubscriber is a ChangeSubscriber whose interest and outcome a test sets.
type fakeSubscriber struct {
	name     string
	kind     ResourceKind
	err      error
	handled  []ResourceChange
	cronspec string
}

func (f *fakeSubscriber) Name() string { return f.name }

func (f *fakeSubscriber) Interested(c ResourceChange) bool { return c.Kind == f.kind }

func (f *fakeSubscriber) Handle(_ context.Context, c ResourceChange) error {
	f.handled = append(f.handled, c)
	return f.err
}

// fakeSweeper is a fakeSubscriber that also sweeps.
type fakeSweeper struct {
	fakeSubscriber
	swept int
}

func (f *fakeSweeper) SweepCronspec() string { return f.cronspec }

func (f *fakeSweeper) Sweep(context.Context) error {
	f.swept++
	return nil
}

// fakeQueue stands in for asynq: it records queued tasks, fails task types
// listed in fail, and rejects a task id it has already seen with
// asynq.ErrTaskIDConflict, as asynq does while the earlier task is retained.
type fakeQueue struct {
	t      *testing.T
	fail   map[string]error
	queued []*asynq.Task
	ids    map[string]bool
}

// newFakeQueue returns a mock asynq client backed by a fakeQueue.
func newFakeQueue(t *testing.T) (*mockAsynq.MockClient, *fakeQueue) {
	q := &fakeQueue{t: t, fail: map[string]error{}, ids: map[string]bool{}}
	ac := mockAsynq.NewMockClient(gomock.NewController(t))
	ac.EXPECT().EnqueueContext(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(q.enqueue).AnyTimes()
	return ac, q
}

// enqueue implements EnqueueContext for the fake.
func (q *fakeQueue) enqueue(_ context.Context, task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	if err := q.fail[task.Type()]; err != nil {
		return nil, err
	}
	for _, opt := range opts {
		if opt.Type() == asynq.TaskIDOpt {
			id := opt.Value().(string)
			if q.ids[id] {
				return nil, asynq.ErrTaskIDConflict
			}
			q.ids[id] = true
		}
	}
	q.queued = append(q.queued, task)
	return &asynq.TaskInfo{}, nil
}

// take returns the tasks queued since the last take and forgets them.
func (q *fakeQueue) take() []*asynq.Task {
	tasks := q.queued
	q.queued = nil
	return tasks
}

// testConnectionChange builds a state change for a new connection.
func testConnectionChange() ResourceChange {
	return ResourceChange{
		Kind:       ResourceKindConnection,
		ResourceId: apid.New(apid.PrefixConnection),
		Namespace:  "root.team",
		Aspects:    AspectState,
	}
}

func TestNewChangeRegistry(t *testing.T) {
	// Each name is a task type, so two subscribers can't share one.
	_, err := newChangeRegistry(nil, aplog.NewNoopLogger(),
		&fakeSubscriber{name: "same"}, &fakeSubscriber{name: "same"})
	require.ErrorContains(t, err, `duplicate resource change subscriber name "same"`)

	// Empty names, and names that would extend the task type, are rejected.
	_, err = newChangeRegistry(nil, aplog.NewNoopLogger(), &fakeSubscriber{})
	require.Error(t, err)
	_, err = newChangeRegistry(nil, aplog.NewNoopLogger(), &fakeSubscriber{name: "a:b"})
	require.Error(t, err)

	// The production subscribers are valid, so the core service constructs.
	s := &service{}
	_, err = newChangeRegistry(nil, aplog.NewNoopLogger(), s.changeSubscribers()...)
	require.NoError(t, err)
}

func TestChangeRegistryDispatch(t *testing.T) {
	t.Run("only interested subscribers get a task", func(t *testing.T) {
		ac, queue := newFakeQueue(t)
		connections := &fakeSubscriber{name: "connections", kind: ResourceKindConnection}
		namespaces := &fakeSubscriber{name: "namespaces", kind: ResourceKindNamespace}
		registry, err := newChangeRegistry(ac, aplog.NewNoopLogger(), connections, namespaces)
		require.NoError(t, err)

		// A connection change queues one task, for the connection subscriber only.
		change := testConnectionChange()
		require.NoError(t, registry.dispatch(context.Background(), change, "7"))
		queued := queue.take()
		require.Len(t, queued, 1)
		require.Equal(t, "core:resource_change:connections", queued[0].Type())

		// The payload carries the change at its top level.
		var payload ResourceChange
		require.NoError(t, json.Unmarshal(queued[0].Payload(), &payload))
		require.Equal(t, change, payload)

		// Dispatching the same change again is deduplicated by task id and
		// counts as success.
		require.NoError(t, registry.dispatch(context.Background(), change, "7"))
		require.Empty(t, queue.take())
	})

	t.Run("a failed queue doesn't stop other subscribers", func(t *testing.T) {
		ac, queue := newFakeQueue(t)
		queue.fail["core:resource_change:first"] = errors.New("redis down")
		registry, err := newChangeRegistry(ac, aplog.NewNoopLogger(),
			&fakeSubscriber{name: "first", kind: ResourceKindConnection},
			&fakeSubscriber{name: "second", kind: ResourceKindConnection},
		)
		require.NoError(t, err)

		// The first subscriber's failure is returned; the second is still queued.
		err = registry.dispatch(context.Background(), testConnectionChange(), "7")
		require.ErrorContains(t, err, "subscriber first: redis down")
		queued := queue.take()
		require.Len(t, queued, 1)
		require.Equal(t, "core:resource_change:second", queued[0].Type())
	})
}

func TestChangeRegistryTasks(t *testing.T) {
	ac, queue := newFakeQueue(t)
	failing := &fakeSubscriber{name: "failing", kind: ResourceKindConnection, err: errors.New("try again")}
	working := &fakeSweeper{fakeSubscriber: fakeSubscriber{name: "working", kind: ResourceKindConnection, cronspec: "@daily"}}
	registry, err := newChangeRegistry(ac, aplog.NewNoopLogger(), failing, working)
	require.NoError(t, err)
	mux := asynq.NewServeMux()
	registry.registerTasks(mux)

	// A change reaches each subscriber through its own task, so a failing
	// subscriber returns its error for asynq to retry without touching the other.
	change := testConnectionChange()
	require.NoError(t, registry.dispatch(context.Background(), change, "1"))
	queued := queue.take()
	require.Len(t, queued, 2)
	require.EqualError(t, mux.ProcessTask(context.Background(), queued[0]), "try again")
	require.NoError(t, mux.ProcessTask(context.Background(), queued[1]))
	require.Equal(t, []ResourceChange{change}, failing.handled)
	require.Equal(t, []ResourceChange{change}, working.handled)

	// Payloads that can never succeed are dropped without retrying.
	err = mux.ProcessTask(context.Background(), asynq.NewTask("core:resource_change:working", []byte("{")))
	require.True(t, errors.Is(err, asynq.SkipRetry))
	err = mux.ProcessTask(context.Background(), asynq.NewTask("core:resource_change:working", []byte(`{}`)))
	require.True(t, errors.Is(err, asynq.SkipRetry))
	require.Len(t, working.handled, 1)

	// Only the sweeper gets a periodic task, on its own schedule, and its
	// handler runs the sweep.
	cron := registry.cronTasks()
	require.Len(t, cron, 1)
	require.Equal(t, "core:resource_change_sweep:working", cron[0].Task.Type())
	require.Equal(t, "@daily", cron[0].Cronspec)
	require.NoError(t, mux.ProcessTask(context.Background(), cron[0].Task))
	require.Equal(t, 1, working.swept)
}
