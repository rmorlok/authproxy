package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apasynq"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/database"
)

// ResourceChange says that one resource changed: which resource, and which
// aspects of it. It deliberately carries no values, so changes can be merged,
// delivered out of order or more than once, and subscribers read current state
// themselves. It is the same type the database records in the resource change
// outbox, so a relay can hand claimed rows to subscribers unchanged.
//
// See docs/src/content/docs/development/design/resource-change-events.md.
type ResourceChange = database.ResourceChangeRecord

// ResourceKind names the kind of resource a change is about.
type ResourceKind = database.ResourceChangeKind

// ChangeAspects is a bitmask of what changed about a resource.
type ChangeAspects = database.ResourceChangeAspects

// Resource kinds and change aspects, re-exported from the database layer so
// core code reads in its own vocabulary.
const (
	ResourceKindConnection = database.ResourceChangeKindConnection
	ResourceKindConnector  = database.ResourceChangeKindConnector
	ResourceKindNamespace  = database.ResourceChangeKindNamespace
	ResourceKindToolSet    = database.ResourceChangeKindToolSet

	AspectCreated = database.ResourceChangeAspectCreated
	AspectState   = database.ResourceChangeAspectState
	AspectLabels  = database.ResourceChangeAspectLabels
	AspectSpec    = database.ResourceChangeAspectSpec
	AspectDeleted = database.ResourceChangeAspectDeleted
)

// ChangeSubscriber is a resource or feature that keeps derived state in step
// with other resources. Implementations must be idempotent and must read current
// state when handling a change, because changes carry no values and can arrive
// late, out of order or more than once.
type ChangeSubscriber interface {
	// Name is stable and unique. It becomes the subscriber's asynq task type,
	// core:resource_change:<name>, so renaming it strands queued tasks.
	Name() string

	// Interested reports whether a change needs this subscriber's attention. It
	// is evaluated before queueing and must not do I/O.
	Interested(c ResourceChange) bool

	// Handle does the follow-up work for one change. Returning an error lets
	// asynq retry; returning an error wrapping asynq.SkipRetry drops it.
	Handle(ctx context.Context, c ResourceChange) error
}

// ChangeSweeper is optionally implemented by subscribers that can repair
// everything they derive. The registry schedules Sweep as a periodic task, as
// the backstop for changes that were never published or whose tasks failed.
type ChangeSweeper interface {
	// SweepCronspec is the asynq cron spec for the sweep.
	SweepCronspec() string

	// Sweep repairs everything the subscriber derives.
	Sweep(ctx context.Context) error
}

const (
	// resourceChangeTaskTypePrefix prefixes each subscriber's handler task type.
	resourceChangeTaskTypePrefix = "core:resource_change:"

	// resourceChangeSweepTaskTypePrefix prefixes each sweeper's periodic task
	// type.
	resourceChangeSweepTaskTypePrefix = "core:resource_change_sweep:"
)

// changePublisher is where producers send committed changes. The registry is
// the production implementation; tests replace it with a recorder and assert
// which changes were published instead of which subscriber tasks were queued.
type changePublisher interface {
	publish(ctx context.Context, c ResourceChange)
}

// changeRegistry holds every change subscriber and delivers changes to them.
// Delivery here is the first phase of the design: after the producer's commit,
// queue one asynq task per interested subscriber, logging failures for each
// subscriber's sweep to repair. A later phase delivers from the outbox instead.
type changeRegistry struct {
	subscribers []ChangeSubscriber
	ac          apasynq.Client
	logger      *slog.Logger
}

// newChangeRegistry builds a registry for subscribers. It returns an error for
// an empty name, or a name that two subscribers share, because each name is a
// task type and asynq can route a type to only one handler.
func newChangeRegistry(
	ac apasynq.Client,
	logger *slog.Logger,
	subscribers ...ChangeSubscriber,
) (*changeRegistry, error) {
	seen := make(map[string]bool, len(subscribers))
	for _, sub := range subscribers {
		name := sub.Name()
		if name == "" {
			return nil, errors.New("resource change subscriber name is required")
		}
		if strings.Contains(name, ":") {
			return nil, fmt.Errorf("resource change subscriber name %q must not contain ':'", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate resource change subscriber name %q", name)
		}
		seen[name] = true
	}

	return &changeRegistry{
		subscribers: subscribers,
		ac:          ac,
		logger:      logger,
	}, nil
}

// subscriberTaskType returns the task type that carries changes to sub.
func subscriberTaskType(sub ChangeSubscriber) string {
	return resourceChangeTaskTypePrefix + sub.Name()
}

// sweeperTaskType returns the periodic task type for sub's sweep.
func sweeperTaskType(sub ChangeSubscriber) string {
	return resourceChangeSweepTaskTypePrefix + sub.Name()
}

// publish queues one task for each subscriber interested in c. The change has
// already committed, so queueing doesn't depend on the caller's context staying
// live, and a failure is logged rather than returned: the producer's write has
// succeeded, and the subscriber's sweep repairs what the lost task would have
// done.
func (r *changeRegistry) publish(ctx context.Context, c ResourceChange) {
	payload, err := json.Marshal(c)
	if err != nil {
		r.logger.Error(
			"failed to encode resource change",
			"kind", c.Kind,
			"resource_id", c.ResourceId,
			"error", err,
		)
		return
	}

	ctx = context.WithoutCancel(ctx)
	for _, sub := range r.subscribers {
		if !sub.Interested(c) {
			continue
		}

		task := asynq.NewTask(subscriberTaskType(sub), payload)
		if _, err := r.ac.EnqueueContext(ctx, task); err != nil {
			r.logger.Error(
				"failed to queue resource change for subscriber",
				"subscriber", sub.Name(),
				"kind", c.Kind,
				"resource_id", c.ResourceId,
				"namespace", c.Namespace,
				"error", err,
			)
		}
	}
}

// registerTasks adds a handler for each subscriber's change task and each
// sweeper's periodic task.
func (r *changeRegistry) registerTasks(mux *asynq.ServeMux) {
	for _, sub := range r.subscribers {
		mux.HandleFunc(subscriberTaskType(sub), r.changeHandler(sub))
		if sweeper, ok := sub.(ChangeSweeper); ok {
			mux.HandleFunc(sweeperTaskType(sub), r.sweepHandler(sub, sweeper))
		}
	}
}

// cronTasks returns a periodic task for each subscriber that is a sweeper.
func (r *changeRegistry) cronTasks() []*asynq.PeriodicTaskConfig {
	var tasks []*asynq.PeriodicTaskConfig
	for _, sub := range r.subscribers {
		if sweeper, ok := sub.(ChangeSweeper); ok {
			tasks = append(tasks, &asynq.PeriodicTaskConfig{
				Task:     asynq.NewTask(sweeperTaskType(sub), nil),
				Cronspec: sweeper.SweepCronspec(),
			})
		}
	}
	return tasks
}

// changeHandler decodes a change task and hands it to sub. A payload that
// doesn't decode, or names no resource kind, can never succeed, so it is
// dropped without retrying.
func (r *changeRegistry) changeHandler(sub ChangeSubscriber) asynq.HandlerFunc {
	return func(ctx context.Context, t *asynq.Task) error {
		var c ResourceChange
		if err := json.Unmarshal(t.Payload(), &c); err != nil {
			return fmt.Errorf("%s: invalid resource change payload: %v: %w", t.Type(), err, asynq.SkipRetry)
		}
		if c.Kind == database.ResourceChangeKindUntracked {
			return fmt.Errorf("%s: resource change has no kind: %w", t.Type(), asynq.SkipRetry)
		}

		logger := aplog.
			NewBuilder(r.logger).
			WithTask(t).
			WithCtx(ctx).
			Build()
		logger.Debug(
			"handling resource change",
			"subscriber", sub.Name(),
			"kind", c.Kind,
			"resource_id", c.ResourceId,
			"aspects", uint32(c.Aspects),
		)

		return sub.Handle(ctx, c)
	}
}

// sweepHandler runs sweeper's repair pass for sub.
func (r *changeRegistry) sweepHandler(
	sub ChangeSubscriber,
	sweeper ChangeSweeper,
) asynq.HandlerFunc {
	return func(ctx context.Context, t *asynq.Task) error {
		logger := aplog.NewBuilder(r.logger).
			WithTask(t).
			WithCtx(ctx).
			Build()
		logger.Info(
			"resource change sweep started",
			"subscriber", sub.Name(),
		)
		defer logger.Info(
			"resource change sweep completed",
			"subscriber", sub.Name(),
		)

		return sweeper.Sweep(ctx)
	}
}

// changeSubscribers lists every resource change subscriber. Registration is
// explicit and kept here, rather than in init() functions, so a reader can find
// every dependency on a resource kind in one place.
func (s *service) changeSubscribers() []ChangeSubscriber {
	return []ChangeSubscriber{
		&toolSetChangeSubscriber{s: s},
	}
}

// publishChange sends a committed change to its subscribers. Producers call it
// after their write commits, naming only the resource and what changed.
func (s *service) publishChange(ctx context.Context, c ResourceChange) {
	if s.changes == nil {
		// Hand-built test services that don't exercise changes have no publisher.
		return
	}
	s.changes.publish(ctx, c)
}
