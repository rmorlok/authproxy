package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/google/uuid"
	apauthcore "github.com/rmorlok/authproxy/internal/apauth/core"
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
	// ResourceChangeKindUntracked marks a resource whose changes are not
	// recorded in the outbox, because no subscriber watches its kind yet.
	// Shared write helpers take a kind so that tracked resources record their
	// changes automatically; callers for untracked resources pass this value
	// and the helper records nothing. It is the zero value and is never
	// stored: validation rejects a record with this kind. Give the resource a
	// real kind, and record its writes, when a subscriber needs its changes.
	ResourceChangeKindUntracked ResourceChangeKind = ""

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

	// ActorId is the actor whose request made the change, or empty when no
	// actor was on the write's context, such as for background label
	// propagation. A recorder fills it from its transaction's context when the
	// caller leaves it empty. It is for logging, telemetry and audit only:
	// subscribers read current state and must not behave differently based on
	// who made the change.
	ActorId apid.ID
}

// validate reports ErrInvalidResourceChange when r cannot be recorded.
func (r ResourceChangeRecord) validate() error {
	if r.Kind == ResourceChangeKindUntracked {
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
func (c *ResourceChange) cols() []string {
	return []string{
		"id",
		"resource_kind",
		"resource_id",
		"namespace",
		"aspects",
		"actor_id",
		"created_at",
	}
}

// fields returns scan targets matching resourceChangeReadCols.
func (c *ResourceChange) fields() []any {
	return []any{
		&c.Id,
		&c.Kind,
		&c.ResourceId,
		&c.Namespace,
		&c.Aspects,
		&c.ActorId,
		&c.CreatedAt,
	}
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
func (s *service) recordResourceChange(
	ctx context.Context,
	tx *sql.Tx,
	change ResourceChangeRecord,
) error {
	if err := change.validate(); err != nil {
		return err
	}
	_, err := s.sq.
		Insert(ResourceChangesTable).
		Columns(
			"resource_kind",
			"resource_id",
			"namespace",
			"aspects",
			"actor_id",
			"created_at",
		).
		// The id is bound as a plain string because apid.ID stores an empty id as
		// NULL, and kinds keyed by path record an empty resource_id instead.
		Values(
			change.Kind,
			string(change.ResourceId),
			change.Namespace,
			change.Aspects,
			// An empty actor id is stored as NULL.
			change.ActorId,
			apctx.GetNowUtcMicrosecond(ctx),
		).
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

	// actorId is the actor on the transaction's context when it began, or
	// empty when there was none. Record stamps it on changes that don't name
	// an actor of their own.
	actorId apid.ID
}

// Record appends change to the outbox inside the recorder's transaction. A
// change that doesn't name an actor is attributed to the actor on the
// transaction's context, if any.
func (r *resourceChangeRecorder) Record(change ResourceChangeRecord) error {
	if change.ActorId.IsNil() {
		change.ActorId = r.actorId
	}
	if err := r.s.recordResourceChange(r.ctx, r.tx, change); err != nil {
		return err
	}
	r.recorded = true
	return nil
}

// resourceChangeTarget names the resource a conditional write may change and
// the change to record when the write actually changes it.
type resourceChangeTarget struct {
	// Kind is the changed resource's kind.
	Kind ResourceChangeKind

	// ResourceId identifies the resource. It is empty for kinds keyed by path,
	// such as namespaces.
	ResourceId apid.ID

	// NamespaceColumn is the column the write returns as the change's
	// namespace. Empty means "namespace", which most tables use. The
	// namespaces table sets "path", since a namespace's change carries its own
	// path.
	NamespaceColumn string

	// Aspects says what the write changes.
	Aspects ResourceChangeAspects
}

// updateOneAndRecord runs update in the recorder's transaction and, when it
// updated a row, records target's change with that row's namespace. It
// returns whether a row was updated. update must match at most one row; more
// is reported as ErrViolation.
//
// It is for writes whose WHERE clause states the change, such as `deleted_at
// IS NULL` for a delete or `state <> new` for a state change, so a row comes
// back only when the write really changed something. Starting a transaction
// with such a write takes SQLite's write lock before anything is read, and on
// PostgreSQL the condition is re-evaluated against a concurrent writer that
// commits first. Either way the comparison is against committed state, so a
// real change is never skipped and a one-time change, such as a deletion, is
// recorded once. The namespace comes back from the write itself, so recording
// needs no extra read.
//
// When nothing was updated, callers decide what that means, such as running
// an unconditional write to keep a no-op's side effects, or reporting
// ErrNotFound.
func (r *resourceChangeRecorder) updateOneAndRecord(
	update sq.UpdateBuilder,
	target resourceChangeTarget,
) (bool, error) {
	rows, err := update.
		Suffix("RETURNING " + target.namespaceColumn()).
		RunWith(r.tx).
		QueryContext(r.ctx)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	var namespace string
	updated := 0
	for rows.Next() {
		if err := rows.Scan(&namespace); err != nil {
			return false, err
		}
		updated++
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if updated > 1 {
		return false, fmt.Errorf("%s update matched %d rows: %w", target.Kind, updated, ErrViolation)
	}
	if updated == 0 {
		return false, nil
	}

	// Close before recording so the insert doesn't run while this statement's
	// result set is still open on the transaction's connection.
	if err := rows.Close(); err != nil {
		return false, err
	}

	return true, r.recordChange(target.Kind, target.ResourceId, namespace, target.Aspects)
}

// namespaceColumn returns the column holding the target's namespace,
// defaulting to "namespace".
func (t resourceChangeTarget) namespaceColumn() string {
	if t.NamespaceColumn == "" {
		return "namespace"
	}
	return t.NamespaceColumn
}

// recordChange records aspects for one resource in the recorder's transaction.
// It records nothing for ResourceChangeKindUntracked, so shared write helpers
// can call it for every resource and only tracked kinds reach the outbox.
func (r *resourceChangeRecorder) recordChange(
	kind ResourceChangeKind,
	id apid.ID,
	namespace string,
	aspects ResourceChangeAspects,
) error {
	if kind == ResourceChangeKindUntracked {
		return nil
	}

	return r.Record(ResourceChangeRecord{
		Kind:       kind,
		ResourceId: id,
		Namespace:  namespace,
		Aspects:    aspects,
	})
}

// recordLabelsChange records a labels change for one resource only when its
// effective labels differ between before and after. Effective labels include
// the carried-forward and implicit apxy/ labels, because subscribers such as
// ToolSet selectors can match on them. A write that leaves the labels as they
// were, or a resource of an untracked kind, records nothing.
func (r *resourceChangeRecorder) recordLabelsChange(
	kind ResourceChangeKind,
	id apid.ID,
	namespace string,
	before, after Labels,
) error {
	if labelsEqual(before, after) {
		return nil
	}

	return r.recordChange(kind, id, namespace, ResourceChangeAspectLabels)
}

// transactionWithResourceChanges runs fn through transaction, handing it a
// recorder whose Record writes changes in the same transaction as fn's writes.
// Commit, rollback and panic handling are transaction's. After a successful
// commit that recorded at least one change it calls the committed hook; a
// rollback or a failed commit never does, so the relay is never woken for
// changes that did not land.
func (s *service) transactionWithResourceChanges(
	ctx context.Context,
	fn func(tx *sql.Tx, changes *resourceChangeRecorder) error,
) error {
	recorder := &resourceChangeRecorder{s: s, ctx: ctx, actorId: actorIdFromContext(ctx)}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		recorder.tx = tx
		return fn(tx, recorder)
	})
	if err != nil {
		return err
	}

	if recorder.recorded {
		s.notifyResourceChangesCommitted()
	}
	return nil
}

// actorIdFromContext returns the id of the authenticated actor on ctx, or an
// empty id when the context carries no authenticated request, as in background
// tasks.
func actorIdFromContext(ctx context.Context) apid.ID {
	actor := apauthcore.ActorFromContext(ctx)
	if actor == nil {
		return apid.Nil
	}
	return actor.GetId()
}

// ClaimResourceChanges leases up to limit unpublished changes, in id order, to
// the caller for lease, and returns them with a new claim token. Rows another
// claim still holds are skipped; rows whose lease lapsed are claimed again,
// which is how a crashed relay's work is recovered. An empty claim means nothing
// was claimable.
//
// The claim is one UPDATE that picks its candidates in a subquery and returns
// the rows it leased. Being a single write statement matters on both providers:
// SQLite takes the write lock before reading the candidates, so a producer
// committing mid-claim cannot fail it with SQLITE_BUSY_SNAPSHOT as a
// read-then-write transaction would; and the statement runs with ctx, so
// cancellation also stops the wait for a pool connection. The outer predicate
// repeats the claimable condition, so when two relays race on PostgreSQL the
// loser's update rechecks each locked row after the winner commits and skips it;
// each row goes to exactly one claim, and the loser may come back short.
func (s *service) ClaimResourceChanges(
	ctx context.Context,
	limit int,
	lease time.Duration,
) (*ResourceChangeClaim, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("resource change claim limit must be positive, got %d", limit)
	}
	if lease <= 0 {
		return nil, fmt.Errorf("resource change claim lease must be positive, got %s", lease)
	}

	now := apctx.GetNowUtcMicrosecond(ctx)
	claim := &ResourceChangeClaim{
		Token:        uuid.NewString(),
		ClaimedUntil: now.Add(lease),
	}
	claimable := sq.And{
		sq.Eq{"published_at": nil},
		sq.Or{
			sq.Eq{"claimed_until": nil},
			sq.LtOrEq{"claimed_until": now},
		},
	}

	// The candidate subquery keeps relative placeholders; the outer UPDATE numbers
	// every parameter for the provider.
	candidates := s.sq.
		Select("id").
		From(ResourceChangesTable).
		Where(claimable).
		OrderBy("id").
		Limit(uint64(limit)).
		PlaceholderFormat(sq.Question)

	rows, err := s.sq.
		Update(ResourceChangesTable).
		Set("claimed_until", claim.ClaimedUntil).
		Set("claim_token", claim.Token).
		Where(sq.Expr("id IN (?)", candidates)).
		Where(claimable).
		Suffix("RETURNING " + strings.Join(new(ResourceChange).cols(), ", ")).
		RunWith(s.db).
		QueryContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to claim resource changes: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var change ResourceChange
		if err := rows.Scan(change.fields()...); err != nil {
			return nil, fmt.Errorf("failed to read claimed resource change: %w", err)
		}
		claim.Changes = append(claim.Changes, change)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to claim resource changes: %w", err)
	}

	// RETURNING does not promise an order, and the relay dispatches in id order.
	sort.Slice(claim.Changes, func(i, j int) bool {
		return claim.Changes[i].Id < claim.Changes[j].Id
	})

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
		Set("published_at", apctx.GetNowUtcMicrosecond(ctx)).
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
