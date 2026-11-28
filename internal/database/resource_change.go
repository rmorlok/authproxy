package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/google/uuid"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
)

// ResourceChangesTable is the outbox of resource changes awaiting delivery to
// change subscribers. See docs/src/content/docs/development/design/resource-change-events.md.
const ResourceChangesTable = "resource_changes"

// ResourceChangeKind names the kind of resource a change is about. Subscribers
// filter on it, so values are stable identifiers and never renamed.
type ResourceChangeKind string

const (
	ResourceChangeKindConnection ResourceChangeKind = "connection"
	ResourceChangeKindConnector  ResourceChangeKind = "connector"
	ResourceChangeKindNamespace  ResourceChangeKind = "namespace"
	ResourceChangeKindToolSet    ResourceChangeKind = "toolset"
)

// ResourceChangeAspects is a bitmask of what changed about a resource. Changes
// to the same resource are merged by OR-ing their aspects, so each bit must mean
// "this may have changed; read current state" rather than describe a value.
type ResourceChangeAspects uint32

const (
	// ResourceChangeAspectCreated means the resource was created.
	ResourceChangeAspectCreated ResourceChangeAspects = 1 << iota
	// ResourceChangeAspectState means the resource's lifecycle state changed.
	ResourceChangeAspectState
	// ResourceChangeAspectLabels means the resource's effective labels changed,
	// including labels it inherits from a parent.
	ResourceChangeAspectLabels
	// ResourceChangeAspectSpec means the resource's user-editable spec changed.
	ResourceChangeAspectSpec
	// ResourceChangeAspectDeleted means the resource was soft-deleted.
	ResourceChangeAspectDeleted

	// resourceChangeAspectsAll is every defined aspect, for validation.
	resourceChangeAspectsAll = ResourceChangeAspectCreated |
		ResourceChangeAspectState |
		ResourceChangeAspectLabels |
		ResourceChangeAspectSpec |
		ResourceChangeAspectDeleted
)

// ErrInvalidResourceChange is returned when a change to record is missing its
// kind or namespace, or names no aspect or an undefined one.
var ErrInvalidResourceChange = errors.New("invalid resource change")

// ResourceChangeRecord is a change to append to the outbox: which resource
// changed and which aspects of it. It deliberately carries no values, so that
// changes can be merged and delivered more than once or out of order.
type ResourceChangeRecord struct {
	// Kind is the kind of resource that changed. Required.
	Kind ResourceChangeKind
	// ResourceId identifies the resource. It is empty for kinds keyed by path,
	// such as namespaces, whose path is in Namespace.
	ResourceId apid.ID
	// Namespace is the resource's namespace, or its own path for a namespace.
	// Required, so subscribers can narrow candidates without a read.
	Namespace string
	// Aspects says what changed. At least one defined aspect is required.
	Aspects ResourceChangeAspects
}

// validate reports ErrInvalidResourceChange when r cannot be recorded.
func (r ResourceChangeRecord) validate() error {
	if r.Kind == "" {
		return fmt.Errorf("%w: kind is required", ErrInvalidResourceChange)
	}
	if r.Namespace == "" {
		return fmt.Errorf("%w: namespace is required", ErrInvalidResourceChange)
	}
	if r.Aspects == 0 {
		return fmt.Errorf("%w: at least one aspect is required", ErrInvalidResourceChange)
	}
	if r.Aspects&^resourceChangeAspectsAll != 0 {
		return fmt.Errorf("%w: undefined aspects %#x", ErrInvalidResourceChange, uint32(r.Aspects&^resourceChangeAspectsAll))
	}
	return nil
}

// ResourceChange is a recorded change read back from the outbox by a relay.
type ResourceChange struct {
	// Id is the outbox row's id. It orders claims roughly by recording time, but
	// a lower id can commit after a higher one, so it is not a high-water mark.
	Id int64
	ResourceChangeRecord
	// CreatedAt is when the change was recorded.
	CreatedAt time.Time
}

// resourceChangeReadCols are the columns ResourceChange scans, in fields order.
func resourceChangeReadCols() []string {
	return []string{"id", "resource_kind", "resource_id", "namespace", "aspects", "created_at"}
}

// fields returns scan targets matching resourceChangeReadCols.
func (c *ResourceChange) fields() []any {
	return []any{&c.Id, &c.Kind, &c.ResourceId, &c.Namespace, &c.Aspects, &c.CreatedAt}
}

// ResourceChangeClaim is a batch of unpublished changes leased to one relay.
// Only the holder of Token can mark these rows published, and only while no
// other relay has reclaimed them after the lease lapsed.
type ResourceChangeClaim struct {
	// Token is unique to this claim.
	Token string
	// Changes are the claimed rows in id order. Empty when nothing was pending.
	Changes []ResourceChange
	// ClaimedUntil is when the lease lapses and the rows become claimable again.
	ClaimedUntil time.Time
}

// ResourceChangeBacklog describes the unpublished part of the outbox, for
// relay metrics and alerts.
type ResourceChangeBacklog struct {
	// Pending is how many changes are not yet published, claimed or not.
	Pending int64
	// OldestCreatedAt is when the oldest unpublished change was recorded, or nil
	// when nothing is pending.
	OldestCreatedAt *time.Time
}

// resourceChangeTime returns the current time as stored in the outbox: UTC,
// because SQLite compares datetimes as text, and to the microsecond, because
// that is PostgreSQL's precision.
func resourceChangeTime(ctx context.Context) time.Time {
	return apctx.GetClock(ctx).Now().UTC().Truncate(time.Microsecond)
}

// SetResourceChangesCommittedHook sets the function called after a write
// transaction that recorded at least one change commits. The relay uses it to
// wake up without the database layer depending on Redis. The hook runs on the
// writer's goroutine after the commit, so it must return quickly and must not
// write to the database. nil removes the hook.
func (s *service) SetResourceChangesCommittedHook(hook func()) {
	if hook == nil {
		s.changesCommittedHook.Store(nil)
		return
	}
	s.changesCommittedHook.Store(&hook)
}

// notifyResourceChangesCommitted calls the committed hook, if one is set.
func (s *service) notifyResourceChangesCommitted() {
	if hook := s.changesCommittedHook.Load(); hook != nil {
		(*hook)()
	}
}

// recordResourceChange appends change to the outbox inside tx, so the row
// commits or rolls back with the write it describes. Writes should normally
// record through transactionWithResourceChanges, which also wakes the relay
// after the commit.
func (s *service) recordResourceChange(ctx context.Context, tx *sql.Tx, change ResourceChangeRecord) error {
	if err := change.validate(); err != nil {
		return err
	}
	_, err := s.sq.
		Insert(ResourceChangesTable).
		Columns("resource_kind", "resource_id", "namespace", "aspects", "created_at").
		// The id is bound as a plain string because apid.ID stores an empty id as
		// NULL, and kinds keyed by path record an empty resource_id instead.
		Values(change.Kind, string(change.ResourceId), change.Namespace, change.Aspects, resourceChangeTime(ctx)).
		RunWith(tx).
		ExecContext(ctx)
	if err != nil {
		return fmt.Errorf("failed to record resource change: %w", err)
	}
	return nil
}

// resourceChangeRecorder records changes inside one write transaction and
// remembers whether it recorded any, so the committed hook runs only when there
// is something for the relay to do.
type resourceChangeRecorder struct {
	s        *service
	ctx      context.Context
	tx       *sql.Tx
	recorded bool
}

// Record appends change to the outbox inside the recorder's transaction.
func (r *resourceChangeRecorder) Record(change ResourceChangeRecord) error {
	if err := r.s.recordResourceChange(r.ctx, r.tx, change); err != nil {
		return err
	}
	r.recorded = true
	return nil
}

// transactionWithResourceChanges runs fn in a transaction whose writes may
// record resource changes through the recorder. The transaction commits when fn
// returns nil and rolls back otherwise, including on panic, which is re-raised.
// After a successful commit that recorded at least one change it calls the
// committed hook; a rollback or a failed commit never does.
func (s *service) transactionWithResourceChanges(
	ctx context.Context,
	fn func(tx *sql.Tx, changes *resourceChangeRecorder) error,
) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	committed := false
	defer func() {
		if committed {
			return
		}
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			s.logger.Error("failed to roll back resource change transaction", "error", rbErr)
		}
	}()

	recorder := &resourceChangeRecorder{s: s, ctx: ctx, tx: tx}
	if err := fn(tx, recorder); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true

	if recorder.recorded {
		s.notifyResourceChangesCommitted()
	}
	return nil
}

// ClaimResourceChanges leases up to limit unpublished changes, in id order, to
// the caller for lease, and returns them with a new claim token. Rows another
// claim still holds are skipped; rows whose lease lapsed are claimed again,
// which is how a crashed relay's work is recovered. An empty claim means nothing
// was claimable.
//
// The rows are chosen and then leased in one transaction. The lease update
// rechecks that each row is still unpublished and unclaimed, so when two relays
// race for the same rows each row goes to exactly one of them.
func (s *service) ClaimResourceChanges(ctx context.Context, limit int, lease time.Duration) (*ResourceChangeClaim, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("resource change claim limit must be positive, got %d", limit)
	}
	if lease <= 0 {
		return nil, fmt.Errorf("resource change claim lease must be positive, got %s", lease)
	}

	now := resourceChangeTime(ctx)
	claim := &ResourceChangeClaim{
		Token:        uuid.NewString(),
		ClaimedUntil: now.Add(lease),
	}
	claimable := sq.And{
		sq.Eq{"published_at": nil},
		sq.Or{sq.Eq{"claimed_until": nil}, sq.LtOrEq{"claimed_until": now}},
	}

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, _ *resourceChangeRecorder) error {
		rows, err := s.sq.
			Select("id").
			From(ResourceChangesTable).
			Where(claimable).
			OrderBy("id").
			Limit(uint64(limit)).
			RunWith(tx).
			QueryContext(ctx)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}

		_, err = s.sq.
			Update(ResourceChangesTable).
			Set("claimed_until", claim.ClaimedUntil).
			Set("claim_token", claim.Token).
			Where(sq.Eq{"id": ids}).
			Where(claimable).
			RunWith(tx).
			ExecContext(ctx)
		if err != nil {
			return err
		}

		// Read back only what this claim won, which may be fewer rows than were
		// selected if another relay leased some of them first.
		claimed, err := s.sq.
			Select(resourceChangeReadCols()...).
			From(ResourceChangesTable).
			Where(sq.Eq{"claim_token": claim.Token}).
			OrderBy("id").
			RunWith(tx).
			QueryContext(ctx)
		if err != nil {
			return err
		}
		defer claimed.Close()
		for claimed.Next() {
			var change ResourceChange
			if err := claimed.Scan(change.fields()...); err != nil {
				return err
			}
			claim.Changes = append(claim.Changes, change)
		}
		return claimed.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to claim resource changes: %w", err)
	}
	return claim, nil
}

// MarkResourceChangesPublished marks claim's changes as delivered and returns
// how many it marked. Only rows still holding claim's token are marked: a row
// that another relay reclaimed after this claim's lease lapsed is left for that
// relay, so a count below len(claim.Changes) means part of the claim was lost.
// Marking after the lease lapsed is still allowed when nobody reclaimed the
// rows, because the dispatch they record has already happened.
func (s *service) MarkResourceChangesPublished(ctx context.Context, claim *ResourceChangeClaim) (int64, error) {
	if claim == nil || len(claim.Changes) == 0 {
		return 0, nil
	}
	ids := make([]int64, 0, len(claim.Changes))
	for _, change := range claim.Changes {
		ids = append(ids, change.Id)
	}

	result, err := s.sq.
		Update(ResourceChangesTable).
		Set("published_at", resourceChangeTime(ctx)).
		Where(sq.Eq{"id": ids, "claim_token": claim.Token, "published_at": nil}).
		RunWith(s.db).
		ExecContext(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to mark resource changes published: %w", err)
	}
	return result.RowsAffected()
}

// PurgePublishedResourceChanges hard-deletes changes published before before
// and returns how many it removed. Unpublished changes are never purged,
// however old. Published rows are kept until then only for debugging.
func (s *service) PurgePublishedResourceChanges(ctx context.Context, before time.Time) (int64, error) {
	result, err := s.sq.
		Delete(ResourceChangesTable).
		Where(sq.Lt{"published_at": before.UTC().Truncate(time.Microsecond)}).
		RunWith(s.db).
		ExecContext(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to purge published resource changes: %w", err)
	}
	return result.RowsAffected()
}

// CountPendingResourceChanges reports how many changes are unpublished and when
// the oldest of them was recorded.
func (s *service) CountPendingResourceChanges(ctx context.Context) (*ResourceChangeBacklog, error) {
	backlog := &ResourceChangeBacklog{}
	err := s.sq.
		Select("count(*)").
		From(ResourceChangesTable).
		Where(sq.Eq{"published_at": nil}).
		RunWith(s.db).
		QueryRowContext(ctx).
		Scan(&backlog.Pending)
	if err != nil {
		return nil, fmt.Errorf("failed to count pending resource changes: %w", err)
	}
	if backlog.Pending == 0 {
		return backlog, nil
	}

	// Read the column rather than min(created_at): SQLite returns an aggregate
	// of a datetime column as text, which does not scan into a time.
	var oldest time.Time
	err = s.sq.
		Select("created_at").
		From(ResourceChangesTable).
		Where(sq.Eq{"published_at": nil}).
		OrderBy("created_at", "id").
		Limit(1).
		RunWith(s.db).
		QueryRowContext(ctx).
		Scan(&oldest)
	if errors.Is(err, sql.ErrNoRows) {
		// Everything was published between the two reads.
		backlog.Pending = 0
		return backlog, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read oldest pending resource change: %w", err)
	}
	backlog.OldestCreatedAt = &oldest
	return backlog, nil
}
