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

// queuedTasks records the tasks a mock asynq client is asked to queue, failing
// those whose type is in fail.
func queuedTasks(t *testing.T, fail map[string]error) (*mockAsynq.MockClient, *[]*asynq.Task) {
	ac := mockAsynq.NewMockClient(gomock.NewController(t))
	queued := &[]*asynq.Task{}
	ac.EXPECT().EnqueueContext(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
			// Delivery must not depend on the producer's request staying live.
			require.NoError(t, ctx.Err())
			*queued = append(*queued, task)
			return nil, fail[task.Type()]
		}).AnyTimes()
	return ac, queued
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

func TestChangeRegistryPublish(t *testing.T) {
	t.Run("only interested subscribers get a task", func(t *testing.T) {
		ac, queued := queuedTasks(t, nil)
		connections := &fakeSubscriber{name: "connections", kind: ResourceKindConnection}
		namespaces := &fakeSubscriber{name: "namespaces", kind: ResourceKindNamespace}
		registry, err := newChangeRegistry(ac, aplog.NewNoopLogger(), connections, namespaces)
		require.NoError(t, err)

		// A connection change on a cancelled request queues one task, for the
		// connection subscriber only.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		change := testConnectionChange()
		registry.publish(ctx, change)
		require.Len(t, *queued, 1)
		require.Equal(t, "core:resource_change:connections", (*queued)[0].Type())

		// The payload is the change itself.
		var payload ResourceChange
		require.NoError(t, json.Unmarshal((*queued)[0].Payload(), &payload))
		require.Equal(t, change, payload)
	})

	t.Run("a failed queue doesn't stop other subscribers", func(t *testing.T) {
		ac, queued := queuedTasks(t, map[string]error{"core:resource_change:first": errors.New("redis down")})
		registry, err := newChangeRegistry(ac, aplog.NewNoopLogger(),
			&fakeSubscriber{name: "first", kind: ResourceKindConnection},
			&fakeSubscriber{name: "second", kind: ResourceKindConnection},
		)
		require.NoError(t, err)

		// The first subscriber's task fails to queue; the second is still queued.
		registry.publish(context.Background(), testConnectionChange())
		require.Len(t, *queued, 2)
		require.Equal(t, "core:resource_change:second", (*queued)[1].Type())
	})
}

func TestChangeRegistryTasks(t *testing.T) {
	ac, queued := queuedTasks(t, nil)
	failing := &fakeSubscriber{name: "failing", kind: ResourceKindConnection, err: errors.New("try again")}
	working := &fakeSweeper{fakeSubscriber: fakeSubscriber{name: "working", kind: ResourceKindConnection, cronspec: "@daily"}}
	registry, err := newChangeRegistry(ac, aplog.NewNoopLogger(), failing, working)
	require.NoError(t, err)
	mux := asynq.NewServeMux()
	registry.registerTasks(mux)

	// A change reaches each subscriber through its own task, so a failing
	// subscriber returns its error for asynq to retry without touching the other.
	change := testConnectionChange()
	registry.publish(context.Background(), change)
	require.Len(t, *queued, 2)
	require.EqualError(t, mux.ProcessTask(context.Background(), (*queued)[0]), "try again")
	require.NoError(t, mux.ProcessTask(context.Background(), (*queued)[1]))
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
