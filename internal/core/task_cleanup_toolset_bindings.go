package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
)

const (
	// toolSetBindingCleanupSubscriberName identifies the deletion and sweep tasks.
	toolSetBindingCleanupSubscriberName = "toolset_binding_cleanup"

	// toolSetBindingCleanupSweepCronspec bounds the delay before the next repair pass.
	toolSetBindingCleanupSweepCronspec = "@hourly"
)

// toolSetBindingCleanupSubscriber retires bindings and their generated Tools
// when either parent is deleted. It rereads the tombstone on delivery to allow
// for duplicate and out-of-order events. The binding retirement transaction
// records each generated Tool's deletion in the outbox.
type toolSetBindingCleanupSubscriber struct {
	s *service
}

var (
	_ ChangeSubscriber = (*toolSetBindingCleanupSubscriber)(nil)
	_ ChangeSweeper    = (*toolSetBindingCleanupSubscriber)(nil)
)

// Name returns the subscriber's stable task name.
func (t *toolSetBindingCleanupSubscriber) Name() string {
	return toolSetBindingCleanupSubscriberName
}

// Interested reports whether the change includes deletion of a binding parent.
func (t *toolSetBindingCleanupSubscriber) Interested(c ResourceChange) bool {
	return c.Aspects&AspectDeleted != 0 &&
		(c.Kind == ResourceKindToolSet || c.Kind == ResourceKindConnection)
}

// Handle retires the bindings of the one parent named by the change.
func (t *toolSetBindingCleanupSubscriber) Handle(ctx context.Context, c ResourceChange) error {
	if !t.Interested(c) {
		return nil
	}

	prefix := apid.PrefixToolSet
	if c.Kind == ResourceKindConnection {
		prefix = apid.PrefixConnection
	}
	// A missing ID is reserved for the sweep. Reject it in an event task.
	if !c.ResourceId.HasPrefix(prefix) {
		return fmt.Errorf("toolset binding cleanup: invalid %s id %q: %w", c.Kind, c.ResourceId, asynq.SkipRetry)
	}
	return t.retireBindings(ctx, c.Kind, c.ResourceId)
}

// SweepCronspec returns how often to repair missed deletions.
func (t *toolSetBindingCleanupSubscriber) SweepCronspec() string {
	return toolSetBindingCleanupSweepCronspec
}

// Sweep repairs bindings for both kinds of deleted parents, including deletions
// from before the outbox existed. Each kind is scanned even if the other fails.
func (t *toolSetBindingCleanupSubscriber) Sweep(ctx context.Context) error {
	toolSetErr := t.retireBindings(ctx, ResourceKindToolSet, apid.Nil)
	connectionErr := t.retireBindings(ctx, ResourceKindConnection, apid.Nil)
	return errors.Join(toolSetErr, connectionErr)
}

// retireBindings pages through live bindings of the deleted parent, or all
// deleted parents of the given kind during a sweep. A failed binding stays
// eligible for retry while later bindings can still be retired.
func (t *toolSetBindingCleanupSubscriber) retireBindings(
	ctx context.Context,
	kind ResourceKind,
	id apid.ID,
) error {
	var after apid.ID
	var scanErr, firstFailure error
	failed := 0
	for ctx.Err() == nil {
		page, err := t.s.db.ListToolSetBindingsWithDeletedParent(ctx, kind, id, after)
		if err != nil {
			scanErr = fmt.Errorf("list toolset bindings for deleted %s %q: %w", kind, id, err)
			break
		}
		for _, binding := range page {
			if ctx.Err() != nil {
				break
			}
			// A zero selector revision is accepted only when a locked parent
			// is deleted. The write rechecks this and the binding epoch.
			err := t.s.db.DeleteToolSetBinding(ctx, binding.Id, binding.Epoch, 0)
			if err != nil && !errors.Is(err, database.ErrNotFound) {
				failed++
				if firstFailure == nil {
					firstFailure = fmt.Errorf("binding %s: %w", binding.Id, err)
				}
			}
		}
		if len(page) < database.ToolSetBindingCleanupPageSize {
			break
		}
		after = page[len(page)-1].Id
	}
	if failed > 0 {
		firstFailure = fmt.Errorf("retiring toolset bindings failed %d times: %w", failed, firstFailure)
	}
	return errors.Join(firstFailure, scanErr, ctx.Err())
}
