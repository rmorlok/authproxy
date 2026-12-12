package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/apredis"
	"github.com/rmorlok/authproxy/internal/database"
)

const (
	// ResourceChangeWakeChannel is the Redis pub/sub channel a committed write
	// publishes on to wake the relay before its next poll.
	ResourceChangeWakeChannel = "resource_changes:wake"

	// relayPollInterval bounds how long a change waits for the relay when its
	// wake-up is lost.
	relayPollInterval = time.Second

	// relayRowLease is how long a claimed batch is held. A relay that dies or
	// fails mid-batch leaves the rows to be claimed again after it.
	relayRowLease = time.Minute

	// relayBatchSize is the most rows a single claim takes.
	relayBatchSize = 100

	// relayMinBackoff and relayMaxBackoff bound the wait after a failed drain.
	relayMinBackoff = time.Second
	relayMaxBackoff = 30 * time.Second

	// relayTaskRetention is how long asynq keeps a dispatched task's id after it
	// completes, so a redelivered batch is deduplicated. It must outlast the row
	// lease, after which an unmarked batch is claimed again.
	relayTaskRetention = 10 * time.Minute

	// relayWakeTimeout bounds the Redis publish a committed write makes to wake
	// the relay.
	relayWakeTimeout = time.Second
)

// changeRelay delivers changes from the resource change outbox to subscribers.
// Exactly one relay should run at a time; the worker holds a Redis lock while
// it runs one. Each drain claims a batch under a row lease, merges changes to
// the same resource, dispatches them to interested subscribers with
// deduplicating task ids, and marks the batch published.
type changeRelay struct {
	db       database.DB
	registry *changeRegistry
	r        apredis.Client
	logger   *slog.Logger

	// pollInterval, rowLease and batchSize default to the relay constants and
	// are shortened by tests.
	pollInterval time.Duration
	rowLease     time.Duration
	batchSize    int
}

// newChangeRelay builds the relay for s's database and subscribers.
func (s *service) newChangeRelay() *changeRelay {
	return &changeRelay{
		db:           s.db,
		registry:     s.registry,
		r:            s.r,
		logger:       s.logger.With("component", "resource-change-relay"),
		pollInterval: relayPollInterval,
		rowLease:     relayRowLease,
		batchSize:    relayBatchSize,
	}
}

// RunResourceChangeRelay runs the resource change relay until ctx is done. The
// caller must ensure only one relay runs at a time; the worker does so with a
// Redis lock that cancels ctx if it is lost.
func (s *service) RunResourceChangeRelay(ctx context.Context) error {
	return s.newChangeRelay().Run(ctx)
}

// Run drains the outbox, then waits for a wake-up or the poll interval and
// drains again, until ctx is done. A failed drain doesn't end the loop: it
// backs off exponentially up to relayMaxBackoff, ignoring wake-ups, and tries
// again. Run returns nil when ctx ends.
func (r *changeRelay) Run(ctx context.Context) error {
	wake := r.subscribeWake(ctx)
	backoff := time.Duration(0)

	for {
		err := r.drain(ctx)
		if ctx.Err() != nil {
			return nil
		}

		wait := r.pollInterval
		wakeable := wake
		if err != nil {
			backoff = nextRelayBackoff(backoff)
			wait = backoff
			// A wake-up during a backoff would retry a failing dependency early.
			wakeable = nil
			r.logger.Error(
				"resource change relay drain failed",
				"error", err,
				"retry_in", backoff,
			)
		} else {
			backoff = 0
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-wakeable:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// nextRelayBackoff doubles the previous backoff within the relay's bounds.
func nextRelayBackoff(previous time.Duration) time.Duration {
	if previous < relayMinBackoff {
		return relayMinBackoff
	}
	return min(previous*2, relayMaxBackoff)
}

// subscribeWake subscribes to ResourceChangeWakeChannel and returns a channel
// that receives a value when a wake-up arrives. Several wake-ups between reads
// collapse into one, since one drain covers them all. The subscription ends
// with ctx. Without Redis, it returns nil, which never receives, and the relay
// relies on polling.
func (r *changeRelay) subscribeWake(ctx context.Context) <-chan struct{} {
	if r.r == nil {
		return nil
	}

	pubsub := r.r.Subscribe(ctx, ResourceChangeWakeChannel)
	messages := pubsub.Channel()
	wake := make(chan struct{}, 1)
	go func() {
		defer pubsub.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-messages:
				if !ok {
					return
				}
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}
	}()
	return wake
}

// drain claims and delivers batches until a claim comes back empty. A drain
// that finds nothing logs nothing.
func (r *changeRelay) drain(ctx context.Context) error {
	for {
		claimed, err := r.relayBatch(ctx)
		if err != nil {
			return err
		}
		if claimed == 0 {
			return nil
		}
	}
}

// relayBatch claims one batch, dispatches it and marks it published, returning
// how many rows it claimed. If any dispatch fails, the batch is left unmarked:
// its row lease expires and it is claimed again, and the subscribers that did
// receive it are deduplicated by task id.
func (r *changeRelay) relayBatch(ctx context.Context) (int, error) {
	claim, err := r.db.ClaimResourceChanges(ctx, r.batchSize, r.rowLease)
	if err != nil {
		return 0, fmt.Errorf("claim resource changes: %w", err)
	}
	if len(claim.Changes) == 0 {
		return 0, nil
	}

	merged := mergeResourceChanges(claim.Changes)
	var errs []error
	for _, m := range merged {
		if err := r.registry.dispatch(
			ctx,
			m.change,
			strconv.FormatInt(m.highestId, 10), // dedupe key
		); err != nil {
			errs = append(errs, fmt.Errorf("dispatch %s %s: %w", m.change.Kind, m.change.ResourceId, err))
		}
	}
	if len(errs) > 0 {
		return len(claim.Changes), errors.Join(errs...)
	}

	marked, err := r.db.MarkResourceChangesPublished(ctx, claim)
	if err != nil {
		return len(claim.Changes), fmt.Errorf("mark resource changes published: %w", err)
	}
	if marked < int64(len(claim.Changes)) {
		// The lease lapsed and another claim took some rows; that claim delivers
		// them, and task ids deduplicate what this one already dispatched.
		r.logger.Warn(
			"resource change claim lapsed before it was marked",
			"claimed", len(claim.Changes),
			"marked", marked,
		)
	}

	r.logger.Info(
		"relayed resource changes",
		"claimed", len(claim.Changes),
		"merged", len(merged),
		"marked", marked,
	)

	return len(claim.Changes), nil
}

// mergedResourceChange is one resource's changes within a batch, combined.
type mergedResourceChange struct {
	change ResourceChange

	// highestId is the newest outbox row merged in. It identifies the merged
	// change in dispatched task ids, so a redelivered batch is deduplicated.
	highestId int64
}

// resourceChangeKey identifies a resource within a batch. Kinds keyed by path,
// such as namespaces, have no id and are told apart by namespace.
type resourceChangeKey struct {
	kind      ResourceKind
	id        apid.ID
	namespace string
}

// mergeResourceChanges combines claimed rows for the same resource by OR-ing
// their aspects, keeping the order in which each resource first appears. Rows
// arrive in id order, so the last row merged is the newest: it sets the merged
// change's highest id, and its actor, when it has one, is the one kept.
func mergeResourceChanges(rows []database.ResourceChange) []mergedResourceChange {
	merged := make([]mergedResourceChange, 0, len(rows))
	index := make(map[resourceChangeKey]int, len(rows))
	for _, row := range rows {
		key := resourceChangeKey{kind: row.Kind, id: row.ResourceId, namespace: row.Namespace}
		i, ok := index[key]
		if !ok {
			index[key] = len(merged)
			merged = append(merged, mergedResourceChange{change: row.ResourceChangeRecord, highestId: row.Id})
			continue
		}

		m := &merged[i]
		m.change.Aspects |= row.Aspects
		m.highestId = row.Id
		if !row.ActorId.IsNil() {
			m.change.ActorId = row.ActorId
		}
	}

	return merged
}

// wakeResourceChangeRelay publishes a wake-up for the relay. It is the
// database's committed hook, so it runs after the commit on the writer's
// goroutine; the publish runs in the background with a short timeout so a slow
// or unavailable Redis never delays the write. While one publish is in flight,
// further wake-ups are skipped: one drain covers every change committed so far,
// and a change it misses is picked up on the relay's next poll.
func (s *service) wakeResourceChangeRelay() {
	if s.r == nil || !s.relayWakeInFlight.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.relayWakeInFlight.Store(false)

		ctx, cancel := context.WithTimeout(context.Background(), relayWakeTimeout)
		defer cancel()

		if err := s.r.Publish(ctx, ResourceChangeWakeChannel, "").Err(); err != nil {
			s.logger.Debug("failed to wake resource change relay", "error", err)
		}
	}()
}
