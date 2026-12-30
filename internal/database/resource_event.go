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
	apauthcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
)

// ResourceEventsTable is the retained, sequenced stream of published resource
// changes that host applications read. The relay fills it when it marks outbox
// rows published; nothing else writes it.
const ResourceEventsTable = "resource_events"

// resourceEventSequenceTable holds the single counter row that numbers
// resource events.
const resourceEventSequenceTable = "resource_event_sequence"

// MaxResourceEventListLimit is the most events one ListResourceEvents call
// returns.
const MaxResourceEventListLimit = 1000

// ResourceEvent is one published resource change in the event stream. It is
// an immutable copy of an outbox row, numbered when the relay published it.
// Like the outbox row, it names the resource and the aspects that changed,
// never their values.
type ResourceEvent struct {
	// Sequence is the event's position in the stream. Sequences start at 1, have
	// no gaps, and only become visible in increasing order, so a reader that
	// resumes after the last sequence it saw never skips an event.
	Sequence int64

	ResourceChangeRecord

	// OccurredAt is when the change was recorded in the outbox, in the write's
	// transaction.
	OccurredAt time.Time

	// PublishedAt is when the relay published the change and copied it here.
	// It follows Sequence closely but not strictly: two publishes overlapping
	// during a relay handover can number and timestamp in opposite orders.
	PublishedAt time.Time
}

// cols lists resource event columns in migration order, matching fields and
// values.
func (e *ResourceEvent) cols() []string {
	return []string{
		"sequence",
		"resource_kind",
		"resource_id",
		"namespace",
		"aspects",
		"actor_id",
		"occurred_at",
		"published_at",
	}
}

// fields returns scan targets matching cols.
func (e *ResourceEvent) fields() []any {
	return []any{
		&e.Sequence,
		&e.Kind,
		&e.ResourceId,
		&e.Namespace,
		&e.Aspects,
		&e.ActorId,
		&e.OccurredAt,
		&e.PublishedAt,
	}
}

// values returns insert values matching cols.
func (e *ResourceEvent) values() []any {
	return []any{
		e.Sequence,
		e.Kind,
		// Bound as a plain string because apid.ID stores an empty id as NULL,
		// and kinds keyed by path, such as namespaces, have an empty id.
		string(e.ResourceId),
		e.Namespace,
		e.Aspects,
		e.ActorId,
		e.OccurredAt,
		e.PublishedAt,
	}
}

// ResourceEventBounds describes the retained part of the event stream.
type ResourceEventBounds struct {
	// Head is the newest sequence assigned, or 0 before any event exists. Every
	// event up to Head is visible to a read that starts after the bounds were
	// read.
	Head int64

	// Oldest is the oldest retained sequence. When retention has removed every
	// event, or none exists yet, it is Head+1. A reader positioned after
	// sequence p has missed events exactly when p < Oldest-1.
	Oldest int64
}

// ResourceEventQuery selects a window of the event stream for
// ListResourceEvents.
type ResourceEventQuery struct {
	// After excludes events at or before this sequence. 0 starts at the oldest
	// retained event.
	After int64

	// Through, when positive, excludes events after this sequence, bounding
	// how many rows one read can scan. 0 means no upper bound.
	Through int64

	// Limit is the most events returned, between 1 and
	// MaxResourceEventListLimit. When more match, the ones nearest the end the
	// read starts from are returned: the lowest sequences, or the highest when
	// Descending is set.
	Limit int

	// Descending returns the newest events first, for showing history. The
	// zero value reads in stream order.
	Descending bool

	// Grants limits the events to resources at least one grant covers, by the
	// namespace and resource id recorded on the event. Empty matches nothing,
	// so a missing permission scope never exposes the stream.
	Grants []apauthcore.ResourceGrant

	// Kinds, when not empty, limits the events to these kinds of resource.
	Kinds []ResourceChangeKind

	// AnyAspects, when not zero, limits the events to those with at least one
	// of these aspects. Matching events keep all of their aspects.
	AnyAspects ResourceChangeAspects

	// ResourceIds and NamespacePaths, when either is not empty, limit the
	// events to the resources they name together. Namespaces are listed by path
	// because their events have no resource id.
	ResourceIds    []apid.ID
	NamespacePaths []string

	// ActorIds, when not empty, limits the events to changes made by these
	// actors, which leaves out changes made without an actor.
	ActorIds []apid.ID
}

// filterCondition combines the caller's filters, which can only narrow what
// Grants allows. With no filters it matches every row.
func (q ResourceEventQuery) filterCondition() sq.Sqlizer {
	condition := sq.And{}
	if len(q.Kinds) > 0 {
		condition = append(condition, sq.Eq{"resource_kind": q.Kinds})
	}
	if q.AnyAspects != 0 {
		condition = append(condition, sq.Expr("(aspects & ?) <> 0", int64(q.AnyAspects)))
	}
	if len(q.ActorIds) > 0 {
		condition = append(condition, sq.Eq{"actor_id": q.ActorIds})
	}

	resources := sq.Or{}
	if len(q.ResourceIds) > 0 {
		resources = append(resources, sq.Eq{"resource_id": q.ResourceIds})
	}
	if len(q.NamespacePaths) > 0 {
		resources = append(resources, sq.Eq{
			"resource_kind": ResourceChangeKindNamespace,
			"namespace":     q.NamespacePaths,
		})
	}
	if len(resources) > 0 {
		condition = append(condition, resources)
	}

	return condition
}

// resourceGrantsCondition matches rows that at least one grant covers. The
// columns must be trusted constants because they are interpolated into SQL.
// With no grants it matches nothing. A row with an empty id, such as a
// namespace's event, only matches grants that aren't limited to ids.
//
// Namespaces are compared as literal prefixes rather than with LIKE, whose
// wildcards and case rules would let a grant on root.team_a reach root.teamXa.
func resourceGrantsCondition(
	namespaceColumn, resourceIdColumn string,
	grants []apauthcore.ResourceGrant,
) sq.Sqlizer {
	if len(grants) == 0 {
		return sq.Expr("1 = 0")
	}

	conditions := make([]sq.Sqlizer, 0, len(grants))
	for _, grant := range grants {
		condition := sq.And{
			toolNamespaceScope(namespaceColumn, []string{grant.NamespaceMatcher}),
		}
		if len(grant.ResourceIds) > 0 {
			condition = append(condition, sq.Eq{
				resourceIdColumn: grant.ResourceIds,
			})
		}
		conditions = append(conditions, condition)
	}

	return balancedOr(conditions)
}

// balancedOr combines conditions with OR as a balanced tree. SQLite parses a
// flat "a OR b OR c" into a tree one level deeper per condition and rejects
// expressions deeper than 1000, while a balanced tree grows only with the
// logarithm of the number of conditions.
func balancedOr(conditions []sq.Sqlizer) sq.Sqlizer {
	if len(conditions) <= 2 {
		return sq.Or(conditions)
	}
	middle := len(conditions) / 2
	return sq.Or{
		balancedOr(conditions[:middle]),
		balancedOr(conditions[middle:]),
	}
}

// publishResourceChangesTx marks the claim's rows published inside tx and
// copies the rows it marked into the event stream. Only rows still carrying
// claim's token and not yet published are marked, so a row that another relay
// reclaimed is copied by that relay instead and every row produces exactly
// one event. It returns how many rows it marked.
//
// The marked rows are numbered from the counter row in outbox id order. The
// counter UPDATE locks that row until tx ends, so a concurrent publish waits,
// takes higher numbers and commits later. That is what makes sequences
// become visible in increasing order with no gaps; a rollback returns the
// numbers along with the counter update.
func (s *service) publishResourceChangesTx(
	ctx context.Context,
	tx *sql.Tx,
	claim *ResourceChangeClaim,
	publishedAt time.Time,
) (int64, error) {
	ids := make([]int64, 0, len(claim.Changes))
	for _, change := range claim.Changes {
		ids = append(ids, change.Id)
	}

	// Marking first means the write lock is taken before any read, which
	// avoids SQLite read-to-write upgrades, and tells us exactly which rows
	// this claim still owns.
	rows, err := s.sq.
		Update(ResourceChangesTable).
		Set("published_at", publishedAt).
		Where(sq.Eq{
			"id":           ids,
			"claim_token":  claim.Token,
			"published_at": nil,
		}).
		Suffix("RETURNING " + strings.Join(new(ResourceChange).cols(), ", ")).
		RunWith(tx).
		QueryContext(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to mark resource changes published: %w", err)
	}

	var marked []ResourceChange
	for rows.Next() {
		var change ResourceChange
		if err := rows.Scan(change.fields()...); err != nil {
			rows.Close()
			return 0, fmt.Errorf("failed to read published resource change: %w", err)
		}
		marked = append(marked, change)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("failed to mark resource changes published: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("failed to mark resource changes published: %w", err)
	}
	if len(marked) == 0 {
		return 0, nil
	}

	// RETURNING does not promise an order; events follow outbox id order so
	// changes recorded earlier get lower sequences within a batch.
	sort.Slice(marked, func(i, j int) bool { return marked[i].Id < marked[j].Id })

	var next int64
	err = s.sq.
		Update(resourceEventSequenceTable).
		Set("next", sq.Expr("next + ?", len(marked))).
		Where(sq.Eq{"id": 1}).
		Suffix("RETURNING next").
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(&next)
	if err != nil {
		return 0, fmt.Errorf("failed to allocate resource event sequences: %w", err)
	}

	// next is now one past the last number allocated to this batch.
	first := next - int64(len(marked))
	insert := s.sq.Insert(ResourceEventsTable).Columns(new(ResourceEvent).cols()...)
	for i, change := range marked {
		event := ResourceEvent{
			Sequence:             first + int64(i),
			ResourceChangeRecord: change.ResourceChangeRecord,
			OccurredAt:           change.CreatedAt,
			PublishedAt:          publishedAt,
		}
		insert = insert.Values(event.values()...)
	}
	if _, err := insert.RunWith(tx).ExecContext(ctx); err != nil {
		return 0, fmt.Errorf("failed to record resource events: %w", err)
	}

	return int64(len(marked)), nil
}

// ListResourceEvents returns events after q.After, up to q.Through when set,
// that q.Grants covers and q's filters match, at most q.Limit of them. They are
// in increasing sequence order, or decreasing when q.Descending is set.
// Sequences become visible in order, so a caller reading forward that resumes
// after the last sequence returned never skips an event.
func (s *service) ListResourceEvents(
	ctx context.Context,
	q ResourceEventQuery,
) ([]ResourceEvent, error) {
	if q.Limit <= 0 || q.Limit > MaxResourceEventListLimit {
		return nil, fmt.Errorf("resource event limit must be between 1 and %d, got %d", MaxResourceEventListLimit, q.Limit)
	}
	if q.After < 0 || q.Through < 0 {
		return nil, errors.New("resource event sequences must not be negative")
	}

	order := "sequence"
	if q.Descending {
		order = "sequence DESC"
	}

	query := s.sq.
		Select(new(ResourceEvent).cols()...).
		From(ResourceEventsTable).
		Where(sq.Gt{"sequence": q.After}).
		Where(resourceGrantsCondition("namespace", "resource_id", q.Grants)).
		Where(q.filterCondition()).
		OrderBy(order).
		Limit(uint64(q.Limit))
	if q.Through > 0 {
		query = query.Where(sq.LtOrEq{"sequence": q.Through})
	}

	rows, err := query.RunWith(s.db).QueryContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list resource events: %w", err)
	}
	defer rows.Close()

	var events []ResourceEvent
	for rows.Next() {
		var event ResourceEvent
		if err := rows.Scan(event.fields()...); err != nil {
			return nil, fmt.Errorf("failed to read resource event: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to list resource events: %w", err)
	}

	return events, nil
}

// GetResourceEventBounds reports the newest assigned sequence and the oldest
// retained one. The head is read first, so every event up to it was already
// committed and none of them can be missing from the stream except by
// retention.
func (s *service) GetResourceEventBounds(
	ctx context.Context,
) (*ResourceEventBounds, error) {
	var next int64
	err := s.sq.
		Select("next").
		From(resourceEventSequenceTable).
		Where(sq.Eq{"id": 1}).
		RunWith(s.db).
		QueryRowContext(ctx).
		Scan(&next)
	if err != nil {
		return nil, fmt.Errorf("failed to read resource event head: %w", err)
	}

	bounds := &ResourceEventBounds{Head: next - 1}

	var oldest sql.NullInt64
	err = s.sq.
		Select("min(sequence)").
		From(ResourceEventsTable).
		RunWith(s.db).
		QueryRowContext(ctx).
		Scan(&oldest)
	if err != nil {
		return nil, fmt.Errorf("failed to read oldest resource event: %w", err)
	}

	// An empty table, whether nothing was published yet or retention removed
	// everything, has no gap to report: the next event will be Head+1.
	bounds.Oldest = bounds.Head + 1
	if oldest.Valid && oldest.Int64 <= bounds.Head {
		bounds.Oldest = oldest.Int64
	}

	return bounds, nil
}

// FirstResourceEventSince returns the lowest retained sequence published at or
// after since, and false when there is none. Overlapping publishes can number
// and timestamp in opposite orders, so events after that sequence can be
// slightly older than since, but none at or after since comes before it.
func (s *service) FirstResourceEventSince(
	ctx context.Context,
	since time.Time,
) (int64, bool, error) {
	// Round up to stored precision, so an event published just before since is
	// not included by truncation.
	at := since.UTC().Truncate(time.Microsecond)
	if at.Before(since) {
		at = at.Add(time.Microsecond)
	}

	var first sql.NullInt64
	err := s.sq.
		Select("min(sequence)").
		From(ResourceEventsTable).
		Where(sq.GtOrEq{"published_at": at}).
		RunWith(s.db).
		QueryRowContext(ctx).
		Scan(&first)
	if err != nil {
		return 0, false, fmt.Errorf("failed to find the first resource event since a time: %w", err)
	}

	return first.Int64, first.Valid, nil
}

// PurgeResourceEvents hard-deletes the prefix of the stream up to the newest
// event published before before, and returns how many it removed. It deletes
// by sequence rather than by PublishedAt, which isn't strictly ordered with
// Sequence, so retention never leaves a gap inside the retained range.
func (s *service) PurgeResourceEvents(
	ctx context.Context,
	before time.Time,
) (int64, error) {
	// The subquery keeps relative placeholders; the outer DELETE numbers every
	// parameter for the provider.
	cutoff := s.sq.
		Select("max(sequence)").
		From(ResourceEventsTable).
		Where(sq.Lt{"published_at": before.UTC().Truncate(time.Microsecond)}).
		PlaceholderFormat(sq.Question)

	result, err := s.sq.
		Delete(ResourceEventsTable).
		Where(sq.Expr("sequence <= (?)", cutoff)).
		RunWith(s.db).
		ExecContext(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to purge resource events: %w", err)
	}

	return result.RowsAffected()
}
