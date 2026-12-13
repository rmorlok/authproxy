package core

import (
	"context"
	"errors"
	"fmt"
	"slices"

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

	// toolSetSweepCronspec is how often every live ToolSet is reconciled again.
	// ToolSet and connection changes, including labels inherited from a
	// namespace or connector, reach ToolSets through the resource change outbox,
	// so the sweep only repairs membership that a bug or a write that fails to
	// record its change left behind.
	toolSetSweepCronspec = "@daily"
)

// toolSetChangeAspects are the connection changes that can alter which ToolSets
// select a connection or whether its bindings can install.
const toolSetChangeAspects = AspectCreated | AspectState | AspectLabels

// toolSetOwnChangeAspects are the ToolSet changes that can alter its
// membership or what its bindings install: creation, a definition change such
// as a new selector, and a state change such as publishing a new primary.
// Spec also covers renames and draft edits, which cost a pass that changes
// nothing; the database cannot tell a selector write apart. The ToolSet's own
// labels and annotations never affect which connections it selects.
const toolSetOwnChangeAspects = AspectCreated | AspectSpec | AspectState

// toolSetChangeSubscriber keeps ToolSet bindings in step with connections and
// ToolSets. A connection's change runs that connection's membership pass across
// every ToolSet that could select it, a ToolSet's change runs that ToolSet's
// pass across every connection, and the sweep re-runs every ToolSet's pass.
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

// Interested reports whether c can affect ToolSet membership: a connection's
// creation, state or effective labels, or a ToolSet's creation, definition or
// state. The binding cleanup subscriber handles deletion of either.
func (t *toolSetChangeSubscriber) Interested(c ResourceChange) bool {
	switch c.Kind {
	case ResourceKindConnection:
		return c.Aspects&toolSetChangeAspects != 0
	case ResourceKindToolSet:
		return c.Aspects&toolSetOwnChangeAspects != 0
	default:
		return false
	}
}

// Handle runs the membership pass for the changed resource: the connection's
// pass for a connection change, or the ToolSet's own pass for a ToolSet
// change. Each pass reads current state, so it is the same whichever aspect
// changed, and a pass for a deleted resource does nothing.
func (t *toolSetChangeSubscriber) Handle(ctx context.Context, c ResourceChange) error {
	if c.ResourceId.IsNil() {
		return fmt.Errorf("toolset change subscriber: %s id not specified: %w", c.Kind, asynq.SkipRetry)
	}

	if c.Kind == ResourceKindToolSet {
		return t.s.reconcileToolSet(ctx, c.ResourceId)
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
func (s *service) reconcileConnectionToolSets(
	ctx context.Context,
	connectionId apid.ID,
) error {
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
					if err := s.reconcileConnectionForToolSet(
						ctx,
						logical,
						connection,
					); err != nil {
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
		s.logger.Warn(
			"skipping toolset that cannot be reconciled",
			"toolset_id", logical.Id,
			"connection_id", connection.Id,
			"error", err,
		)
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
	return slices.Contains(toolSetBindableConnectionStates, state)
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
						s.logger.Error(
							"failed to enqueue toolset reconcile from sweep",
							"toolset_id", page.Results[i].Id,
							"error", err,
						)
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
