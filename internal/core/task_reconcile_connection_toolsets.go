package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

const (
	// toolSetSubscriberName names the ToolSet change subscriber. Its change
	// tasks are core:resource_change:toolsets and its sweep is
	// core:resource_change_sweep:toolsets.
	toolSetSubscriberName = "toolsets"

	// toolSetSweepCronspec is how often every live ToolSet is reconciled again,
	// repairing membership that a missed or failed change left behind. Changes
	// that are not published yet, such as labels a connection inherits from its
	// namespace or connector, also wait for this sweep.
	toolSetSweepCronspec = "@hourly"

	// legacyTaskTypeReconcileConnectionToolSets and legacyTaskTypeSweepToolSets
	// are the task types used before the change registry. Their handlers stay
	// registered for a release so already-queued tasks still run.
	legacyTaskTypeReconcileConnectionToolSets = "core:reconcile_connection_toolsets"
	legacyTaskTypeSweepToolSets               = "core:sweep_toolsets"
)

// toolSetChangeAspects are the connection changes that can alter which ToolSets
// select a connection or whether its bindings can install.
const toolSetChangeAspects = AspectCreated | AspectState | AspectLabels | AspectDeleted

// toolSetChangeSubscriber keeps ToolSet bindings in step with connections. A
// connection's change runs that connection's membership pass across every
// ToolSet that could select it, and the sweep re-runs every ToolSet's pass.
type toolSetChangeSubscriber struct {
	s *service
}

var (
	_ ChangeSubscriber = (*toolSetChangeSubscriber)(nil)
	_ ChangeSweeper    = (*toolSetChangeSubscriber)(nil)
)

// Name returns the subscriber's stable task name.
func (t *toolSetChangeSubscriber) Name() string {
	return toolSetSubscriberName
}

// Interested reports whether c is a connection change that can affect ToolSet
// membership: creation, state, effective labels or deletion.
func (t *toolSetChangeSubscriber) Interested(c ResourceChange) bool {
	return c.Kind == ResourceKindConnection && c.Aspects&toolSetChangeAspects != 0
}

// Handle runs the changed connection's membership pass. The pass reads current
// state, so it is the same whichever aspect changed.
func (t *toolSetChangeSubscriber) Handle(ctx context.Context, c ResourceChange) error {
	if c.ResourceId.IsNil() {
		return fmt.Errorf("toolset change subscriber: connection id not specified: %w", asynq.SkipRetry)
	}
	return t.s.reconcileConnectionToolSets(ctx, c.ResourceId)
}

// SweepCronspec returns how often the ToolSet sweep runs.
func (t *toolSetChangeSubscriber) SweepCronspec() string {
	return toolSetSweepCronspec
}

// Sweep requests a membership pass for every live ToolSet.
func (t *toolSetChangeSubscriber) Sweep(ctx context.Context) error {
	return t.s.sweepToolSets(ctx)
}

// legacyReconcileConnectionToolSetsTaskPayload is the payload of the
// pre-registry per-connection task.
type legacyReconcileConnectionToolSetsTaskPayload struct {
	ConnectionId apid.ID `json:"connectionId"`
}

// legacyReconcileConnectionToolSetsTask runs a per-connection task queued
// before the change registry. Remove it with its task type.
func (s *service) legacyReconcileConnectionToolSetsTask(ctx context.Context, t *asynq.Task) error {
	var p legacyReconcileConnectionToolSetsTaskPayload
	if err := json.Unmarshal(t.Payload(), &p); err != nil {
		return fmt.Errorf("%s json.Unmarshal failed: %v: %w", legacyTaskTypeReconcileConnectionToolSets, err, asynq.SkipRetry)
	}
	if p.ConnectionId.IsNil() {
		return fmt.Errorf("%s connection id not specified: %w", legacyTaskTypeReconcileConnectionToolSets, asynq.SkipRetry)
	}

	return s.reconcileConnectionToolSets(ctx, p.ConnectionId)
}

// legacySweepToolSetsTask runs a sweep queued before the change registry.
// Remove it with its task type.
func (s *service) legacySweepToolSetsTask(ctx context.Context, _ *asynq.Task) error {
	return s.sweepToolSets(ctx)
}

// reconcileConnectionToolSets brings one connection's bindings in line with every
// live ToolSet that could select it. A selector can only reach the ToolSet's own
// namespace and its descendants, so the candidates are the ToolSets in the
// connection's namespace and its ancestors.
//
// For each candidate it applies the same rules as a ToolSet pass: a selected,
// bindable connection gains a binding and installs the primary when configured,
// and a binding whose connection stopped matching is removed. A deleted
// connection is a no-op here; its cleanup is separate.
//
// One ToolSet's failure does not stop the others. Failures are returned together
// so asynq retries the pass, which repeats only reads for finished work.
func (s *service) reconcileConnectionToolSets(ctx context.Context, connectionId apid.ID) error {
	connection, err := s.db.GetConnection(ctx, connectionId)
	if errors.Is(err, database.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	failures := &toolSetReconcileFailures{}
	err = s.db.ListToolSetsBuilder().
		ForNamespaceMatchers(namespace.SplitPathToPrefixes(connection.Namespace)).
		Limit(database.MaxToolSetListLimit).
		Enumerate(
			ctx,
			func(page pagination.PageResult[database.ToolSet]) (pagination.KeepGoing, error) {
				for i := range page.Results {
					logical := &page.Results[i]
					if err := s.reconcileConnectionForToolSet(ctx, logical, connection); err != nil {
						failures.record(s, logical.Id, connection.Id, err)
					}
				}
				return pagination.Continue, ctx.Err()
			},
		)
	if err != nil {
		return err
	}

	if failures.count == 0 {
		return nil
	}
	return fmt.Errorf("reconciling connection %s failed for %d toolsets: %w", connection.Id, failures.count, failures.first)
}

// reconcileConnectionForToolSet applies one ToolSet's selector to one connection.
// A connection that is selected but not bindable, such as one being disconnected,
// keeps any binding it has, matching the ToolSet pass.
//
// A ToolSet whose stored selector or primary no longer compiles is skipped with a
// warning rather than failing the pass. Retrying cannot fix it, its own pass
// reports it, and its non-retryable error must not stop asynq from retrying other
// ToolSets' transient failures in this pass.
func (s *service) reconcileConnectionForToolSet(
	ctx context.Context,
	logical *database.ToolSet,
	connection *database.Connection,
) error {
	membership, err := s.loadToolSetMembership(ctx, logical)
	if errors.Is(err, asynq.SkipRetry) {
		s.logger.Warn("skipping toolset that cannot be reconciled", "toolset_id", logical.Id, "connection_id", connection.Id, "error", err)
		return nil
	}
	if err != nil {
		return err
	}

	if membership.selects(connection) {
		if !isToolSetBindableConnectionState(connection.State) {
			return nil
		}
		return s.reconcileToolSetConnection(ctx, membership, connection)
	}

	binding, err := s.db.GetToolSetBindingForConnection(ctx, logical.Id, connection.Id)
	if errors.Is(err, database.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.removeUnselectedToolSetBinding(ctx, membership, binding)
}

// isToolSetBindableConnectionState reports whether a connection in state may gain
// a binding. See toolSetBindableConnectionStates.
func isToolSetBindableConnectionState(state database.ConnectionState) bool {
	for _, bindable := range toolSetBindableConnectionStates {
		if state == bindable {
			return true
		}
	}
	return false
}

// sweepToolSets requests a membership pass for every live ToolSet. It only fans
// out, so each ToolSet's pass retries on its own and one large ToolSet cannot
// hold up the rest. The sweep never writes ToolSets, so offset paging over them
// cannot skip any. A failed enqueue does not stop the sweep; the failures are
// returned together so asynq retries it, and the duplicate passes a retry
// requests are harmless.
func (s *service) sweepToolSets(ctx context.Context) error {
	failed := 0
	var first error
	err := s.db.ListToolSetsBuilder().
		ForNamespaceMatcher(namespace.Root+namespace.WildcardSuffix).
		Limit(database.MaxToolSetListLimit).
		Enumerate(
			ctx,
			func(page pagination.PageResult[database.ToolSet]) (pagination.KeepGoing, error) {
				for i := range page.Results {
					task, err := newReconcileToolSetTask(page.Results[i].Id)
					if err == nil {
						_, err = s.ac.EnqueueContext(ctx, task)
					}
					if err != nil {
						s.logger.Error("failed to enqueue toolset reconcile from sweep", "toolset_id", page.Results[i].Id, "error", err)
						failed++
						if first == nil {
							first = err
						}
					}
				}
				return pagination.Continue, ctx.Err()
			},
		)
	if err != nil {
		return err
	}

	if failed > 0 {
		return fmt.Errorf("toolset sweep failed to enqueue %d toolsets: %w", failed, first)
	}
	return nil
}
