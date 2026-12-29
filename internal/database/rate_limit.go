package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/hashicorp/go-multierror"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	smeta "github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	rlschema "github.com/rmorlok/authproxy/internal/schema/resources/rate_limit"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

const RateLimitsTable = "rate_limits"

// RateLimit is the flat persistence model for a canonical RateLimit resource.
// Definition stores only RateLimitSpec in the existing JSON column; core owns
// conversion to and from apiVersion/kind/metadata/spec/status.
type RateLimit struct {
	Id          apid.ID
	Namespace   string
	Name        scommon.ResourceName
	Definition  rlschema.RateLimitSpec
	Labels      Labels
	Annotations Annotations
	CreatedAt   time.Time
	UpdatedAt   time.Time
	DeletedAt   *time.Time
}

func (rl *RateLimit) GetNamespace() string {
	return rl.Namespace
}

func (rl *RateLimit) cols() []string {
	return []string{
		"id",
		"namespace",
		"name",
		"definition",
		"labels",
		"annotations",
		"created_at",
		"updated_at",
		"deleted_at",
	}
}

func (rl *RateLimit) fields() []any {
	return []any{
		&rl.Id,
		&rl.Namespace,
		&rl.Name,
		(*rateLimitDefDB)(&rl.Definition),
		&rl.Labels,
		&rl.Annotations,
		&rl.CreatedAt,
		&rl.UpdatedAt,
		&rl.DeletedAt,
	}
}

func (rl *RateLimit) values() []any {
	return []any{
		rl.Id,
		rl.Namespace,
		rl.Name,
		rateLimitDefDB(rl.Definition),
		rl.Labels,
		rl.Annotations,
		rl.CreatedAt,
		rl.UpdatedAt,
		rl.DeletedAt,
	}
}

func (rl *RateLimit) normalize() {
	if rl.Name == "" && !rl.Id.IsNil() {
		rl.Name = scommon.ResourceName(rl.Id.String())
	}
}

// rateLimitDefDB is a database-side wrapper around rlschema.RateLimitSpec that
// implements driver.Valuer and sql.Scanner for the definition column.
type rateLimitDefDB rlschema.RateLimitSpec

func (d rateLimitDefDB) Value() (driver.Value, error) {
	return json.Marshal(rlschema.RateLimitSpec(d))
}

func (d *rateLimitDefDB) Scan(src interface{}) error {
	var b []byte
	switch v := src.(type) {
	case nil:
		return nil
	case []byte:
		b = v
	case string:
		b = []byte(v)
	default:
		return fmt.Errorf("rateLimitDefDB: cannot scan %T", src)
	}
	return json.Unmarshal(b, (*rlschema.RateLimitSpec)(d))
}

func (rl *RateLimit) Validate() error {
	result := &multierror.Error{}

	if rl.Id.IsNil() {
		result = multierror.Append(result, errors.New("id is required"))
	} else if err := rl.Id.ValidatePrefix(apid.PrefixRateLimit); err != nil {
		result = multierror.Append(result, err)
	}

	if err := rl.Name.Validate(); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid rate limit name: %w", err))
	}

	if rl.Namespace == "" {
		result = multierror.Append(result, errors.New("namespace is required"))
	}

	if err := rl.Definition.ValidateForNamespace(rl.Namespace); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid definition: %w", err))
	}

	if err := rl.Labels.Validate(); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid labels: %w", err))
	}

	if err := rl.Annotations.Validate(); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid annotations: %w", err))
	}

	return result.ErrorOrNil()
}

func (s *service) GetRateLimit(ctx context.Context, id apid.ID) (*RateLimit, error) {
	var result RateLimit
	err := s.sq.
		Select(result.cols()...).
		From(RateLimitsTable).
		Where(sq.Eq{
			"id":         id,
			"deleted_at": nil,
		}).
		RunWith(s.db).QueryRow().
		Scan(result.fields()...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &result, nil
}

func (s *service) CreateRateLimit(ctx context.Context, rl *RateLimit) error {
	rl.normalize()

	if err := rl.Validate(); err != nil {
		return err
	}

	return s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		nsLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
			"path":       rl.Namespace,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}

		rl.Labels = ApplyParentCarryForward(
			rl.Labels,
			ParentCarryForward{Rt: NamespaceLabelToken, Labels: nsLabels},
		)
		rl.Labels = InjectSelfImplicitLabels(rl.Id, rl.Name, rl.Namespace, rl.Labels)

		now := apctx.GetClock(ctx).Now()
		rl.CreatedAt = now
		rl.UpdatedAt = now

		dbResult, err := s.sq.
			Insert(RateLimitsTable).
			Columns(rl.cols()...).
			Values(rl.values()...).
			RunWith(tx).
			Exec()
		if err != nil {
			return wrapDatabaseMutationError("failed to create rate limit", err)
		}

		affected, err := dbResult.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to create rate limit: %w", err)
		}

		if affected == 0 {
			return errors.New("failed to create rate limit; no rows inserted")
		}

		// A new resource is created with its first effective labels.
		return changes.recordChange(
			ResourceChangeKindRateLimit,
			rl.Id,
			rl.Namespace,
			ResourceChangeAspectCreated|ResourceChangeAspectLabels,
		)
	})
}

// UpdateRateLimitDefinition replaces the definition column. The caller is
// responsible for validation; this method also checks the definition against
// the stored owning namespace so an invalid scope never reaches the database.
func (s *service) UpdateRateLimitDefinition(ctx context.Context, id apid.ID, def rlschema.RateLimitSpec) (*RateLimit, error) {
	if id.IsNil() {
		return nil, errors.New("rate limit id is required")
	}

	existing, err := s.GetRateLimit(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := def.ValidateForNamespace(existing.Namespace); err != nil {
		return nil, fmt.Errorf("invalid definition: %w", err)
	}

	err = s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		// Every definition write is recorded as a spec change; subscribers read
		// the current definition, so an unchanged rewrite is harmless.
		updated, err := changes.updateOneAndRecord(
			s.sq.Update(RateLimitsTable).
				Set("definition", rateLimitDefDB(def)).
				Set("updated_at", apctx.GetClock(ctx).Now()).
				Where(sq.Eq{"id": id, "deleted_at": nil}),
			resourceChangeTarget{
				Kind:       ResourceChangeKindRateLimit,
				ResourceId: id,
				Aspects:    ResourceChangeAspectSpec,
			},
		)
		if err != nil {
			return fmt.Errorf("failed to update rate limit definition: %w", err)
		}
		if !updated {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return s.GetRateLimit(ctx, id)
}

// UpdateRateLimitName renames one live rate limit addressed by immutable ID.
func (s *service) UpdateRateLimitName(ctx context.Context, id apid.ID, name scommon.ResourceName) (*RateLimit, error) {
	if id.IsNil() {
		return nil, errors.New("rate limit id is required")
	}
	if err := id.ValidatePrefix(apid.PrefixRateLimit); err != nil {
		return nil, fmt.Errorf("invalid rate limit id: %w", err)
	}
	if err := name.Validate(); err != nil {
		return nil, fmt.Errorf("invalid rate limit name: %w", err)
	}

	if err := s.updateResourceNameAndSelfLabels(
		ctx,
		RateLimitsTable,
		id,
		name,
		ResourceChangeKindRateLimit,
	); err != nil {
		return nil, err
	}
	return s.GetRateLimit(ctx, id)
}

// DeleteRateLimit soft-deletes a live rate limit and records its deletion. It
// returns ErrNotFound when no live rate limit has id.
func (s *service) DeleteRateLimit(ctx context.Context, id apid.ID) error {
	return s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		now := apctx.GetClock(ctx).Now()
		deleted, err := changes.updateOneAndRecord(
			s.sq.Update(RateLimitsTable).
				Set("updated_at", now).
				Set("deleted_at", now).
				Where(sq.Eq{"id": id, "deleted_at": nil}),
			resourceChangeTarget{
				Kind:       ResourceChangeKindRateLimit,
				ResourceId: id,
				Aspects:    ResourceChangeAspectDeleted,
			},
		)
		if err != nil {
			return fmt.Errorf("failed to soft delete rate limit: %w", err)
		}

		if !deleted {
			return ErrNotFound
		}

		return nil
	})
}

// UpdateRateLimitLabels replaces all user labels on a rate limit.
func (s *service) UpdateRateLimitLabels(ctx context.Context, id apid.ID, labels map[string]string) (*RateLimit, error) {
	if id.IsNil() {
		return nil, errors.New("rate limit id is required")
	}

	if labels != nil {
		if err := smeta.ValidateUserLabels(labels); err != nil {
			return nil, fmt.Errorf("invalid labels: %w", err)
		}
	}

	var result *RateLimit
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var rl RateLimit
		err := s.sq.
			Select(rl.cols()...).
			From(RateLimitsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).QueryRow().
			Scan(rl.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		merged, now, err := s.replaceUserLabelsInTableTx(
			ctx,
			tx,
			RateLimitsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			rl.Labels,
			Labels(labels),
		)
		if err != nil {
			return err
		}

		if err := changes.recordLabelsChange(
			ResourceChangeKindRateLimit,
			id,
			rl.Namespace,
			rl.Labels,
			merged,
		); err != nil {
			return err
		}

		rl.Labels = merged
		rl.UpdatedAt = now
		result = &rl
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// PutRateLimitLabels merges the supplied labels into the existing set.
func (s *service) PutRateLimitLabels(
	ctx context.Context,
	id apid.ID,
	labels map[string]string,
) (*RateLimit, error) {
	if id.IsNil() {
		return nil, errors.New("rate limit id is required")
	}

	if len(labels) == 0 {
		return s.GetRateLimit(ctx, id)
	}

	if err := smeta.ValidateUserLabels(labels); err != nil {
		return nil, fmt.Errorf("invalid labels: %w", err)
	}

	var result *RateLimit
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var rl RateLimit
		err := s.sq.
			Select(rl.cols()...).
			From(RateLimitsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).QueryRow().
			Scan(rl.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		mergedLabels, now, err := s.putLabelsInTableTx(
			ctx,
			tx,
			RateLimitsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			rl.Labels,
			labels,
		)
		if err != nil {
			return err
		}

		if err := changes.recordLabelsChange(
			ResourceChangeKindRateLimit,
			id,
			rl.Namespace,
			rl.Labels,
			mergedLabels,
		); err != nil {
			return err
		}

		rl.Labels = mergedLabels
		rl.UpdatedAt = now
		result = &rl
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// DeleteRateLimitLabels removes the specified user-label keys.
func (s *service) DeleteRateLimitLabels(
	ctx context.Context,
	id apid.ID,
	keys []string,
) (*RateLimit, error) {
	if id.IsNil() {
		return nil, errors.New("rate limit id is required")
	}

	if len(keys) == 0 {
		return s.GetRateLimit(ctx, id)
	}

	if err := smeta.ValidateUserLabelDeletionKeys(keys); err != nil {
		return nil, fmt.Errorf("invalid label keys: %w", err)
	}

	var result *RateLimit
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var rl RateLimit
		err := s.sq.
			Select(rl.cols()...).
			From(RateLimitsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).QueryRow().
			Scan(rl.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		remainingLabels, now, err := s.deleteLabelsInTableTx(
			ctx,
			tx,
			RateLimitsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			rl.Labels,
			keys,
		)
		if err != nil {
			return err
		}

		if err := changes.recordLabelsChange(
			ResourceChangeKindRateLimit,
			id,
			rl.Namespace,
			rl.Labels,
			remainingLabels,
		); err != nil {
			return err
		}

		rl.Labels = remainingLabels
		rl.UpdatedAt = now
		result = &rl
		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// UpdateRateLimitAnnotations replaces all annotations on a rate limit.
func (s *service) UpdateRateLimitAnnotations(
	ctx context.Context,
	id apid.ID,
	annotations map[string]string,
) (*RateLimit, error) {
	if id.IsNil() {
		return nil, errors.New("rate limit id is required")
	}

	if annotations != nil {
		if err := smeta.ValidateAnnotations(annotations); err != nil {
			return nil, fmt.Errorf("invalid annotations: %w", err)
		}
	}

	var result *RateLimit
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var rl RateLimit
		err := s.sq.
			Select(rl.cols()...).
			From(RateLimitsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).QueryRow().
			Scan(rl.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		now, err := s.updateAnnotationsInTableTx(
			ctx,
			tx,
			RateLimitsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			Annotations(annotations),
		)
		if err != nil {
			return err
		}

		if err := changes.recordAnnotationsChange(
			ResourceChangeKindRateLimit,
			id,
			rl.Namespace,
			rl.Annotations,
			annotations,
		); err != nil {
			return err
		}

		rl.Annotations = annotations
		rl.UpdatedAt = now
		result = &rl
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// PutRateLimitAnnotations merges the supplied annotations into the existing set.
func (s *service) PutRateLimitAnnotations(
	ctx context.Context,
	id apid.ID,
	annotations map[string]string,
) (*RateLimit, error) {
	if id.IsNil() {
		return nil, errors.New("rate limit id is required")
	}

	if len(annotations) == 0 {
		return s.GetRateLimit(ctx, id)
	}

	if err := smeta.ValidateAnnotations(annotations); err != nil {
		return nil, fmt.Errorf("invalid annotations: %w", err)
	}

	var result *RateLimit
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var rl RateLimit
		err := s.sq.
			Select(rl.cols()...).
			From(RateLimitsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).QueryRow().
			Scan(rl.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		mergedAnnotations, now, err := s.putAnnotationsInTableTx(
			ctx,
			tx,
			RateLimitsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			annotations,
		)
		if err != nil {
			return err
		}

		if err := changes.recordAnnotationsChange(
			ResourceChangeKindRateLimit,
			id,
			rl.Namespace,
			rl.Annotations,
			mergedAnnotations,
		); err != nil {
			return err
		}

		rl.Annotations = mergedAnnotations
		rl.UpdatedAt = now
		result = &rl
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// DeleteRateLimitAnnotations removes the specified annotation keys.
func (s *service) DeleteRateLimitAnnotations(
	ctx context.Context,
	id apid.ID,
	keys []string,
) (*RateLimit, error) {
	if id.IsNil() {
		return nil, errors.New("rate limit id is required")
	}

	if len(keys) == 0 {
		return s.GetRateLimit(ctx, id)
	}

	var result *RateLimit
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var rl RateLimit
		err := s.sq.
			Select(rl.cols()...).
			From(RateLimitsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).QueryRow().
			Scan(rl.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		remainingAnnotations, now, err := s.deleteAnnotationsInTableTx(
			ctx,
			tx,
			RateLimitsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			keys,
		)
		if err != nil {
			return err
		}

		if err := changes.recordAnnotationsChange(
			ResourceChangeKindRateLimit,
			id,
			rl.Namespace,
			rl.Annotations,
			remainingAnnotations,
		); err != nil {
			return err
		}

		rl.Annotations = remainingAnnotations
		rl.UpdatedAt = now
		result = &rl
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ----- list builder -----

type RateLimitOrderByField string

const (
	RateLimitOrderById        RateLimitOrderByField = "id"
	RateLimitOrderByCreatedAt RateLimitOrderByField = "created_at"
	RateLimitOrderByUpdatedAt RateLimitOrderByField = "updated_at"
	RateLimitOrderByNamespace RateLimitOrderByField = "namespace"
)

func IsValidRateLimitOrderByField[T string | RateLimitOrderByField](field T) bool {
	switch RateLimitOrderByField(field) {
	case RateLimitOrderById,
		RateLimitOrderByCreatedAt,
		RateLimitOrderByUpdatedAt,
		RateLimitOrderByNamespace:
		return true
	default:
		return false
	}
}

type ListRateLimitsExecutor interface {
	FetchPage(context.Context) pagination.PageResult[RateLimit]
	Enumerate(context.Context, pagination.EnumerateCallback[RateLimit]) error
	// OverrideLimit sets the page size for this continuation request without
	// overwriting the original limit saved in the token.
	OverrideLimit(int32)
}

type ListRateLimitsBuilder interface {
	ListRateLimitsExecutor
	Limit(int32) ListRateLimitsBuilder
	// ResumeAfter pages in key order, continuing after a position taken from
	// PageResult.Position; an empty position starts at the beginning. It cannot be
	// combined with OrderBy.
	ResumeAfter(position string) ListRateLimitsBuilder
	ForNamespaceMatcher(matcher string) ListRateLimitsBuilder
	ForNamespaceMatchers(matchers []string) ListRateLimitsBuilder
	ForName(name scommon.ResourceName) ListRateLimitsBuilder
	OrderBy(RateLimitOrderByField, pagination.OrderBy) ListRateLimitsBuilder
	IncludeDeleted() ListRateLimitsBuilder
	ForLabelSelector(selector string) ListRateLimitsBuilder
}

type listRateLimitsFilters struct {
	s                 *service              `json:"-"`
	NamespaceMatchers []string              `json:"namespaceMatchers,omitempty"`
	NameVal           *scommon.ResourceName `json:"name,omitempty"`
	IncludeDeletedVal bool                  `json:"includeDeleted,omitempty"`
	LabelSelectorVal  *string               `json:"labelSelector,omitempty"`
	Errors            *multierror.Error     `json:"-"`

	// listPaging owns the page size, order and position. See listPaging.
	listPaging[RateLimitOrderByField]
}

func (l *listRateLimitsFilters) addError(e error) ListRateLimitsBuilder {
	l.Errors = multierror.Append(l.Errors, e)
	return l
}

func (l *listRateLimitsFilters) Limit(limit int32) ListRateLimitsBuilder {
	l.listPaging.setLimit(limit)
	return l
}

func (l *listRateLimitsFilters) OverrideLimit(limit int32) {
	l.listPaging.overrideLimit(limit)
}

// ResumeAfter selects key order, continuing after position.
func (l *listRateLimitsFilters) ResumeAfter(position string) ListRateLimitsBuilder {
	l.listPaging.resumeAfter(position)
	return l
}

func (l *listRateLimitsFilters) ForNamespaceMatcher(matcher string) ListRateLimitsBuilder {
	if err := namespace.ValidateMatcher(matcher); err != nil {
		return l.addError(err)
	}
	l.NamespaceMatchers = []string{matcher}
	return l
}

func (l *listRateLimitsFilters) ForNamespaceMatchers(matchers []string) ListRateLimitsBuilder {
	for _, matcher := range matchers {
		if err := namespace.ValidateMatcher(matcher); err != nil {
			return l.addError(err)
		}
	}
	l.NamespaceMatchers = matchers
	return l
}

func (l *listRateLimitsFilters) ForName(name scommon.ResourceName) ListRateLimitsBuilder {
	if err := name.Validate(); err != nil {
		return l.addError(err)
	}
	l.NameVal = &name
	return l
}

func (l *listRateLimitsFilters) OrderBy(field RateLimitOrderByField, by pagination.OrderBy) ListRateLimitsBuilder {
	l.listPaging.setOrder(field, by)
	return l
}

func (l *listRateLimitsFilters) IncludeDeleted() ListRateLimitsBuilder {
	l.IncludeDeletedVal = true
	return l
}

func (l *listRateLimitsFilters) ForLabelSelector(selector string) ListRateLimitsBuilder {
	l.LabelSelectorVal = &selector
	return l
}

func (l *listRateLimitsFilters) FromCursor(ctx context.Context, cursor string) (ListRateLimitsExecutor, error) {
	s := l.s
	parsed, err := pagination.ParseCursor[listRateLimitsFilters](ctx, s.cursorEncryptor, cursor)
	if err != nil {
		return nil, err
	}
	*l = *parsed
	l.s = s
	return l, nil
}

func (l *listRateLimitsFilters) applyRestrictions(ctx context.Context) sq.SelectBuilder {
	q := l.s.sq.
		Select(util.ToPtr(RateLimit{}).cols()...).
		From(RateLimitsTable)

	if l.LabelSelectorVal != nil {
		selector, err := ParseLabelSelector(*l.LabelSelectorVal)
		if err != nil {
			l.addError(err)
		} else {
			q = selector.ApplyToSqlBuilderWithProvider(q, "labels", l.s.cfg.GetProvider())
		}
	}

	if !l.IncludeDeletedVal {
		q = q.Where(sq.Eq{"deleted_at": nil})
	}

	if len(l.NamespaceMatchers) > 0 {
		q = restrictToNamespaceMatchers(q, "namespace", l.NamespaceMatchers)
	}

	if l.NameVal != nil {
		q = q.Where(sq.Eq{"name": *l.NameVal})
	}

	q = l.listPaging.apply(q, "id")

	return q
}

func (l *listRateLimitsFilters) fetchPage(ctx context.Context) pagination.PageResult[RateLimit] {
	var err error

	if err = l.Errors.ErrorOrNil(); err != nil {
		return pagination.PageResult[RateLimit]{Error: err}
	}

	if err = l.listPaging.validate(); err != nil {
		return pagination.PageResult[RateLimit]{Error: err}
	}

	rows, err := l.applyRestrictions(ctx).
		RunWith(l.s.db).
		Query()
	if err != nil {
		return pagination.PageResult[RateLimit]{Error: err}
	}
	defer rows.Close()

	var results []RateLimit
	for rows.Next() {
		var r RateLimit
		err := rows.Scan(r.fields()...)
		if err != nil {
			return pagination.PageResult[RateLimit]{Error: err}
		}
		results = append(results, r)
	}

	page, hasMore, position := nextPage(&l.listPaging, results, func(r RateLimit) string { return string(r.Id) })

	cursor := ""
	if hasMore {
		cursor, err = pagination.MakeCursor(ctx, l.s.cursorEncryptor, l)
		if err != nil {
			return pagination.PageResult[RateLimit]{Error: err}
		}
	}

	return pagination.PageResult[RateLimit]{
		HasMore:  hasMore,
		Results:  page,
		Cursor:   cursor,
		Position: position,
	}
}

func (l *listRateLimitsFilters) FetchPage(ctx context.Context) pagination.PageResult[RateLimit] {
	return l.fetchPage(ctx)
}

func (l *listRateLimitsFilters) Enumerate(ctx context.Context, callback pagination.EnumerateCallback[RateLimit]) error {
	// Key order keeps writes made during the walk from moving its position.
	l.listPaging.startEnumerate()

	var err error
	keepGoing := pagination.Continue
	hasMore := true

	for err == nil && hasMore && bool(keepGoing) {
		result := l.FetchPage(ctx)
		hasMore = result.HasMore

		if result.Error != nil {
			return result.Error
		}
		keepGoing, err = callback(result)
	}

	return err
}

func (s *service) ListRateLimitsBuilder() ListRateLimitsBuilder {
	return &listRateLimitsFilters{
		s: s,
	}
}

func (s *service) ListRateLimitsFromCursor(ctx context.Context, cursor string) (ListRateLimitsExecutor, error) {
	b := &listRateLimitsFilters{
		s: s,
	}
	return b.FromCursor(ctx, cursor)
}
