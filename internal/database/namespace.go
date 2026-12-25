package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/hashicorp/go-multierror"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/httperr"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	smeta "github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

const NamespacesTable = "namespaces"

// Namespace groups resources at one immutable path in the namespace tree.
type Namespace struct {
	Path                      string
	depth                     uint64
	State                     NamespaceState
	KeyId                     *apid.ID
	TargetDataEncryptionKeyId *apid.ID
	Labels                    Labels
	Annotations               Annotations
	CreatedAt                 time.Time
	UpdatedAt                 time.Time
	DeletedAt                 *time.Time

	// DeletionID identifies the operation that claimed this row. Legacy
	// destroying rows without an ID do not authorize a cleanup workflow.
	DeletionID *string
	// DeletionRoot is the requested path shared by the operation's rows.
	DeletionRoot *string
	// DeletionDeadline is the absolute cutoff for graceful cleanup, including retries.
	DeletionDeadline *time.Time
}

func (ns *Namespace) GetNamespace() string {
	return ns.Path
}

// cols lists the stored columns in the order shared by fields and values.
func (ns *Namespace) cols() []string {
	return []string{
		"path",
		"depth",
		"state",
		"key_id",
		"target_data_encryption_key_id",
		"labels",
		"annotations",
		"created_at",
		"updated_at",
		"deleted_at",
		"deletion_id",
		"deletion_root",
		"deletion_deadline",
	}
}

// fields returns scan destinations for a namespace selected with cols.
func (ns *Namespace) fields() []any {
	return []any{
		&ns.Path,
		&ns.depth,
		&ns.State,
		&ns.KeyId,
		&ns.TargetDataEncryptionKeyId,
		&ns.Labels,
		&ns.Annotations,
		&ns.CreatedAt,
		&ns.UpdatedAt,
		&ns.DeletedAt,
		&ns.DeletionID,
		&ns.DeletionRoot,
		&ns.DeletionDeadline,
	}
}

// values returns the insert values corresponding to cols.
func (ns *Namespace) values() []any {
	return []any{
		ns.Path,
		ns.depth,
		ns.State,
		ns.KeyId,
		ns.TargetDataEncryptionKeyId,
		ns.Labels,
		ns.Annotations,
		ns.CreatedAt,
		ns.UpdatedAt,
		ns.DeletedAt,
		ns.DeletionID,
		ns.DeletionRoot,
		ns.DeletionDeadline,
	}
}

func (ns *Namespace) normalize() {
	if ns.State == "" {
		ns.State = NamespaceStateActive
	}

	ns.depth = namespace.DepthOfPath(ns.Path)

	if ns.Path == namespace.Root && ns.KeyId == nil {
		ns.KeyId = rootNamespaceKeyID()
	}
}

func rootNamespaceKeyID() *apid.ID {
	id := GlobalKeyID
	return &id
}

func (ns *Namespace) Validate() error {
	result := &multierror.Error{}

	if err := namespace.ValidatePath(ns.Path); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid namespace path: %w", err))
	}

	if !IsValidNamespaceState(ns.State) {
		result = multierror.Append(result, errors.New("invalid namespace state"))
	}

	if err := ns.Labels.Validate(); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid namespace labels: %w", err))
	}

	if err := ns.Annotations.Validate(); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid namespace annotations: %w", err))
	}

	return result.ErrorOrNil()
}

// restrictToNamespaceMatcher applies a restriction where the query must match the namespace matcher.
func restrictToNamespaceMatcher(q sq.SelectBuilder, field string, matcher string) sq.SelectBuilder {
	return q.Where(namespaceMatcherCondition(field, matcher))
}

// namespaceMatcherCondition returns a squirrel condition for a single namespace
// matcher, with the semantics of namespace.Matches. It compares a literal prefix
// because LIKE treats the underscores allowed in names as wildcards and ignores
// case on SQLite. The field must be a trusted constant because it is
// interpolated into SQL.
func namespaceMatcherCondition(field string, matcher string) sq.Sqlizer {
	return toolNamespaceScope(field, []string{matcher})
}

// restrictToNamespaceMatchers applies a restriction where the query must match at least one of the namespace matchers
// (OR logic). If matchers is empty, no restriction is applied.
func restrictToNamespaceMatchers(q sq.SelectBuilder, field string, matchers []string) sq.SelectBuilder {
	if len(matchers) == 0 {
		return q
	}

	if len(matchers) == 1 {
		return restrictToNamespaceMatcher(q, field, matchers[0])
	}

	conditions := make([]sq.Sqlizer, 0, len(matchers))
	for _, matcher := range matchers {
		conditions = append(conditions, namespaceMatcherCondition(field, matcher))
	}

	return q.Where(sq.Or(conditions))
}

type NamespaceState string

const (
	NamespaceStateActive     NamespaceState = "active"
	NamespaceStateDestroying NamespaceState = "destroying"
	NamespaceStateDestroyed  NamespaceState = "destroyed"
)

func IsValidNamespaceState[T string | NamespaceState](state T) bool {
	switch NamespaceState(state) {
	case NamespaceStateActive, NamespaceStateDestroying, NamespaceStateDestroyed:
		return true
	default:
		return false
	}
}

type NamespaceOrderByField string

const (
	NamespaceOrderByPath      NamespaceOrderByField = "path"
	NamespaceOrderByState     NamespaceOrderByField = "state"
	NamespaceOrderByCreatedAt NamespaceOrderByField = "created_at"
	NamespaceOrderByUpdatedAt NamespaceOrderByField = "updated_at"
)

func IsValidNamespaceOrderByField[T string | NamespaceOrderByField](field T) bool {
	switch NamespaceOrderByField(field) {
	case NamespaceOrderByPath,
		NamespaceOrderByState,
		NamespaceOrderByCreatedAt,
		NamespaceOrderByUpdatedAt:
		return true
	default:
		return false
	}
}

func advanceNamespaceState(cur NamespaceState, next NamespaceState) NamespaceState {
	switch cur {
	case NamespaceState(""):
		return next
	case NamespaceStateActive:
		return next
	case NamespaceStateDestroying:
		if next == NamespaceStateDestroyed {
			return next
		}
		return cur
	case NamespaceStateDestroyed:
		return cur
	}

	return next
}

func (s *service) getNamespaceByPath(
	ctx context.Context,
	tx sq.BaseRunner,
	path string,
) (*Namespace, error) {
	return s.readNamespaceByPath(ctx, tx, path, "")
}

// getNamespaceByPathForWrite reads a namespace like getNamespaceByPath, locking
// its row with rowWriteLock until tx ends, for a read-modify-write of the row.
func (s *service) getNamespaceByPathForWrite(
	ctx context.Context,
	tx sq.BaseRunner,
	path string,
) (*Namespace, error) {
	return s.readNamespaceByPath(ctx, tx, path, s.rowWriteLock())
}

// readNamespaceByPath reads the live namespace at path through tx, appending
// lock, which may be empty, to the query. It returns ErrNotFound when there is
// no such namespace.
func (s *service) readNamespaceByPath(
	ctx context.Context,
	tx sq.BaseRunner,
	path string,
	lock string,
) (*Namespace, error) {
	var result Namespace
	err := s.sq.
		Select(result.cols()...).
		From(NamespacesTable).
		Where(sq.Eq{
			"path":       path,
			"deleted_at": nil,
		}).
		Suffix(lock).
		RunWith(tx).QueryRowContext(ctx).
		Scan(result.fields()...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	return &result, nil
}

// validateNamespaceKeyScope enforces that a namespace can only target a key
// scoped to the namespace itself or one of its ancestors. This keeps a
// namespace from depending on key material owned by a child or sibling
// namespace, which could be deleted independently while the namespace still
// references it. The seeded root key (key_global) naturally satisfies this
// rule for root and its descendants.
func (s *service) validateNamespaceKeyScope(ctx context.Context, runner sq.BaseRunner, path string, keyID apid.ID) error {
	var keyNamespace string
	err := s.sq.
		Select("namespace").
		From(KeysTable).
		Where(sq.Eq{
			"id":         keyID,
			"deleted_at": nil,
		}).
		RunWith(runner).
		QueryRow().
		Scan(&keyNamespace)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("failed to look up encryption key: %w", ErrNotFound)
		}
		return fmt.Errorf("failed to look up encryption key: %w", err)
	}

	if !namespace.IsSameOrChild(keyNamespace, path) {
		return httperr.BadRequestf("encryption key belongs to namespace '%s' which is not the same as or an ancestor of '%s'", keyNamespace, path)
	}

	return nil
}

func (s *service) createNamespace(
	ctx context.Context,
	changes *resourceChangeRecorder,
	ns *Namespace,
) error {
	tx := changes.tx
	ns.normalize()
	prefixes := namespace.SplitPathToPrefixes(ns.Path)
	state := ns.State

	for i := 0; i < len(prefixes)-1; i++ {
		parent, err := s.getNamespaceByPath(ctx, tx, prefixes[i])
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return httperr.BadRequest(
					"", // msg
					httperr.WithPublicErr(
						fmt.Errorf("cannot create namespace '%s' because parent namespace '%s' does not exist or is deleted", ns.Path, prefixes[i]),
					),
				)
			}
			return err
		}

		state = advanceNamespaceState(state, parent.State)
	}

	// Check if the namespace already exists
	_, err := s.getNamespaceByPath(ctx, tx, ns.Path)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	} else if err == nil {
		return fmt.Errorf("cannot create namespace '%s' because it already exists", ns.Path)
	}

	// Update the state so that we are always bound by the parent namespace state
	ns.State = state

	if ns.KeyId != nil {
		if err := s.validateNamespaceKeyScope(ctx, tx, ns.Path, *ns.KeyId); err != nil {
			return err
		}
	}

	// Materialize parent-namespace carry-forward. Each ancestor namespace
	// already stored its own ancestor chain at create time, so it suffices
	// to pull labels from the immediate parent and re-key its user portion
	// under apxy/ns/<k> while forwarding apxy/ entries as-is.
	if len(prefixes) > 1 {
		parentPath := prefixes[len(prefixes)-2]
		parentLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
			"path":       parentPath,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}
		ns.Labels = ApplyParentCarryForward(
			ns.Labels,
			ParentCarryForward{Rt: NamespaceLabelToken, Labels: parentLabels},
		)
	}
	ns.Labels = InjectNamespaceSelfImplicitLabels(ns.Path, ns.Labels)

	now := apctx.GetClock(ctx).Now()
	ns.CreatedAt = now
	ns.UpdatedAt = now

	dbResult, err := s.sq.
		Insert(NamespacesTable).
		Columns(ns.cols()...).
		Values(ns.values()...).
		RunWith(tx).
		Exec()
	if err != nil {
		return fmt.Errorf("failed to create namespace: %w", err)
	}

	affected, err := dbResult.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to create namespace: %w", err)
	}

	if affected == 0 {
		return errors.New("failed to create namespace; no rows inserted")
	}

	// A new resource is created with its first effective labels.
	return changes.recordChange(
		ResourceChangeKindNamespace,
		apid.Nil,
		ns.Path,
		ResourceChangeAspectCreated|ResourceChangeAspectLabels,
	)
}

// CreateNamespace inserts a namespace and records its creation. Only the
// subtree deletion transaction may assign an operation to a namespace.
func (s *service) CreateNamespace(ctx context.Context, ns *Namespace) error {
	if ns.DeletionID != nil || ns.DeletionRoot != nil || ns.DeletionDeadline != nil {
		return errors.New("cannot set deletion metadata when creating a namespace")
	}

	ns.normalize()
	if err := ns.Validate(); err != nil {
		return err
	}

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		return s.createNamespace(ctx, changes, ns)
	})

	return err
}

// EnsureNamespaceByPath ensures that a namespace exists with the given path, creating it if necessary. It will
// recursively create all parent namespaces if they do not exist. If any parent is not active, it will return an error.
func (s *service) EnsureNamespaceByPath(ctx context.Context, path string) error {
	if err := namespace.ValidatePath(path); err != nil {
		return err
	}

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		prefixes := namespace.SplitPathToPrefixes(path)

		for i := 0; i < len(prefixes); i++ {
			ns, err := s.getNamespaceByPath(ctx, tx, prefixes[i])
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					err = s.createNamespace(ctx, changes, &Namespace{
						Path:  prefixes[i],
						State: NamespaceStateActive,
					})
					if err != nil {
						return err
					}
					continue
				}

				return err
			}

			if ns.State != NamespaceStateActive {
				return httperr.BadRequest("", httperr.WithPublicErr(fmt.Errorf("namespace '%s' is not active", prefixes[i])))
			}
		}

		return nil
	})

	return err
}

func (s *service) GetNamespace(ctx context.Context, path string) (*Namespace, error) {
	return s.getNamespaceByPath(ctx, s.db, path)
}

// DeleteNamespace soft-deletes a namespace and records a deleted change when
// this call is the one that deleted it. Deleting an already deleted namespace
// still succeeds and refreshes its timestamps, as before, but records nothing.
// It returns ErrNotFound when no namespace has path.
func (s *service) DeleteNamespace(ctx context.Context, path string) error {
	return s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		now := apctx.GetClock(ctx).Now()
		deleted, err := changes.updateOneAndRecord(
			s.sq.Update(NamespacesTable).
				Set("updated_at", now).
				Set("deleted_at", now).
				Where(sq.Eq{"path": path, "deleted_at": nil}),
			resourceChangeTarget{
				Kind:            ResourceChangeKindNamespace,
				NamespaceColumn: "path",
				Aspects:         ResourceChangeAspectDeleted,
			},
		)
		if err != nil {
			return fmt.Errorf("failed to soft delete namespace: %w", err)
		}

		if deleted {
			return nil
		}

		// No live row: keep refreshing an already deleted row, and report a
		// missing one.
		dbResult, err := s.sq.
			Update(NamespacesTable).
			Set("updated_at", now).
			Set("deleted_at", now).
			Where(sq.Eq{"path": path}).
			RunWith(tx).
			ExecContext(ctx)
		if err != nil {
			return fmt.Errorf("failed to soft delete namespace: %w", err)
		}

		affected, err := dbResult.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to soft delete namespace: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		if affected > 1 {
			return fmt.Errorf("multiple namespaces were soft deleted: %w", ErrViolation)
		}

		return nil
	})
}

func (s *service) SetNamespaceKeyId(
	ctx context.Context,
	path string,
	ekId *apid.ID,
) (*Namespace, error) {
	now := apctx.GetClock(ctx).Now()

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		if ekId != nil {
			if err := s.validateNamespaceKeyScope(ctx, tx, path, *ekId); err != nil {
				return err
			}
		}

		// The encryption key is part of the namespace's spec.
		updated, err := changes.updateOneAndRecord(
			s.sq.Update(NamespacesTable).
				Set("updated_at", now).
				Set("key_id", ekId).
				Where(sq.Eq{"path": path, "deleted_at": nil}),
			resourceChangeTarget{
				Kind:            ResourceChangeKindNamespace,
				NamespaceColumn: "path",
				Aspects:         ResourceChangeAspectSpec,
			},
		)
		if err != nil {
			return fmt.Errorf("failed to set namespace encryption key: %w", err)
		}
		if !updated {
			return ErrNotFound
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	return s.GetNamespace(ctx, path)
}

func (s *service) SetNamespaceState(ctx context.Context, path string, state NamespaceState) error {
	err := s.setStateAndRecord(
		ctx,
		NamespacesTable,
		sq.Eq{
			"path":       path,
			"deleted_at": nil,
		},
		"state", // column
		state,
		resourceChangeTarget{
			Kind:            ResourceChangeKindNamespace,
			NamespaceColumn: "path",
		},
	)
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("failed to set namespace state: %w", err)
	}
	return err
}

type ListNamespacesExecutor interface {
	FetchPage(context.Context) pagination.PageResult[Namespace]
	Enumerate(context.Context, pagination.EnumerateCallback[Namespace]) error
}

type ListNamespacesBuilder interface {
	ListNamespacesExecutor
	Limit(int32) ListNamespacesBuilder
	// ResumeAfter pages in key order, continuing after a position taken from
	// PageResult.Position; an empty position starts at the beginning. It cannot be
	// combined with OrderBy.
	ResumeAfter(position string) ListNamespacesBuilder
	ForPathPrefix(path string) ListNamespacesBuilder
	ForDepth(depth uint64) ListNamespacesBuilder
	ForChildrenOf(path string) ListNamespacesBuilder
	ForNamespaceMatcher(matcher string) ListNamespacesBuilder
	ForNamespaceMatchers(matchers []string) ListNamespacesBuilder
	ForName(name scommon.ResourceName) ListNamespacesBuilder
	ForState(NamespaceState) ListNamespacesBuilder
	OrderBy(NamespaceOrderByField, pagination.OrderBy) ListNamespacesBuilder
	IncludeDeleted() ListNamespacesBuilder
	ForLabelSelector(selector string) ListNamespacesBuilder
}

type listNamespacesFilters struct {
	s                 *service              `json:"-"`
	StatesVal         []NamespaceState      `json:"states,omitempty"`
	PathPrefixVal     string                `json:"pathPrefix,omitempty"`
	DepthVal          *uint64               `json:"depth,omitempty"`
	NamespaceMatchers []string              `json:"namespaceMatchers,omitempty"`
	NameVal           *scommon.ResourceName `json:"name,omitempty"`
	IncludeDeletedVal bool                  `json:"includeDeleted,omitempty"`
	LabelSelectorVal  *string               `json:"labelSelector,omitempty"`
	Errors            *multierror.Error     `json:"-"`

	// listPaging owns the page size, order and position. See listPaging.
	listPaging[NamespaceOrderByField]
}

func (l *listNamespacesFilters) addError(e error) ListNamespacesBuilder {
	l.Errors = multierror.Append(l.Errors, e)
	return l
}

func (l *listNamespacesFilters) Limit(limit int32) ListNamespacesBuilder {
	l.listPaging.setLimit(limit)
	return l
}

// ResumeAfter selects key order, continuing after position.
func (l *listNamespacesFilters) ResumeAfter(position string) ListNamespacesBuilder {
	l.listPaging.resumeAfter(position)
	return l
}

func (l *listNamespacesFilters) ForState(state NamespaceState) ListNamespacesBuilder {
	l.StatesVal = []NamespaceState{state}
	return l
}

func (l *listNamespacesFilters) ForPathPrefix(prefix string) ListNamespacesBuilder {
	l.PathPrefixVal = prefix
	return l
}

func (l *listNamespacesFilters) ForDepth(depth uint64) ListNamespacesBuilder {
	l.DepthVal = &depth
	return l
}

func (l *listNamespacesFilters) ForChildrenOf(path string) ListNamespacesBuilder {
	if err := namespace.ValidatePath(path); err != nil {
		return l.addError(err)
	} else {
		currDepth := namespace.DepthOfPath(path)
		return l.
			ForDepth(currDepth + 1).
			ForPathPrefix(path)
	}
}

func (l *listNamespacesFilters) ForNamespaceMatcher(matcher string) ListNamespacesBuilder {
	if err := namespace.ValidateMatcher(matcher); err != nil {
		return l.addError(err)
	} else {
		l.NamespaceMatchers = []string{matcher}
	}

	return l
}

func (l *listNamespacesFilters) ForNamespaceMatchers(matchers []string) ListNamespacesBuilder {
	for _, matcher := range matchers {
		if err := namespace.ValidateMatcher(matcher); err != nil {
			return l.addError(err)
		}
	}
	l.NamespaceMatchers = matchers
	return l
}

func (l *listNamespacesFilters) ForName(name scommon.ResourceName) ListNamespacesBuilder {
	if err := namespace.ValidateName(string(name)); err != nil {
		return l.addError(err)
	}
	l.NameVal = &name
	return l
}

func (l *listNamespacesFilters) OrderBy(field NamespaceOrderByField, by pagination.OrderBy) ListNamespacesBuilder {
	l.listPaging.setOrder(field, by)
	return l
}

func (l *listNamespacesFilters) IncludeDeleted() ListNamespacesBuilder {
	l.IncludeDeletedVal = true
	return l
}

func (l *listNamespacesFilters) ForLabelSelector(selector string) ListNamespacesBuilder {
	l.LabelSelectorVal = &selector
	return l
}

func (l *listNamespacesFilters) FromCursor(ctx context.Context, cursor string) (ListNamespacesExecutor, error) {
	s := l.s
	parsed, err := pagination.ParseCursor[listNamespacesFilters](ctx, s.cursorEncryptor, cursor)

	if err != nil {
		return nil, err
	}

	*l = *parsed
	l.s = s

	return l, nil
}

func (l *listNamespacesFilters) applyRestrictions(ctx context.Context) sq.SelectBuilder {
	q := l.s.sq.
		Select(util.ToPtr(Namespace{}).cols()...).
		From(NamespacesTable)

	if l.LabelSelectorVal != nil {
		selector, err := ParseLabelSelector(*l.LabelSelectorVal)
		if err != nil {
			l.addError(err)
		} else {
			q = selector.ApplyToSqlBuilderWithProvider(q, "labels", l.s.cfg.GetProvider())
		}
	}

	if l.PathPrefixVal != "" {
		if len(l.PathPrefixVal) >= 2 &&
			string(l.PathPrefixVal[len(l.PathPrefixVal)-1]) == namespace.PathSeparator {
			q = q.Where("(path = ? OR path LIKE ?)", l.PathPrefixVal[:len(l.PathPrefixVal)-2], l.PathPrefixVal+"%")
		} else {
			q = q.Where("(path = ? OR path LIKE ?)", l.PathPrefixVal, l.PathPrefixVal+namespace.PathSeparator+"%")
		}
	}

	if l.DepthVal != nil {
		q = q.Where(sq.Eq{"depth": *l.DepthVal})
	}

	if len(l.StatesVal) > 0 {
		q = q.Where(sq.Eq{"state": l.StatesVal})
	}

	if !l.IncludeDeletedVal {
		q = q.Where(sq.Eq{"deleted_at": nil})
	}

	if len(l.NamespaceMatchers) > 0 {
		q = restrictToNamespaceMatchers(q, "path", l.NamespaceMatchers)
	}

	if l.NameVal != nil {
		escapedName := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(string(*l.NameVal))
		q = q.Where(sq.Or{
			sq.Eq{"path": *l.NameVal},
			sq.Expr(`path LIKE ? ESCAPE '\'`, "%"+namespace.PathSeparator+escapedName),
		})
	}

	q = l.listPaging.apply(q, "path")

	return q
}

func (l *listNamespacesFilters) fetchPage(ctx context.Context) pagination.PageResult[Namespace] {
	var err error

	if err = l.Errors.ErrorOrNil(); err != nil {
		return pagination.PageResult[Namespace]{Error: err}
	}

	if err = l.listPaging.validate(); err != nil {
		return pagination.PageResult[Namespace]{Error: err}
	}

	rows, err := l.applyRestrictions(ctx).
		RunWith(l.s.db).
		Query()
	if err != nil {
		return pagination.PageResult[Namespace]{Error: err}
	}
	defer rows.Close()

	var results []Namespace
	for rows.Next() {
		var r Namespace
		err := rows.Scan(r.fields()...)
		if err != nil {
			return pagination.PageResult[Namespace]{Error: err}
		}
		results = append(results, r)
	}

	page, hasMore, position := nextPage(&l.listPaging, results, func(n Namespace) string { return n.Path })

	cursor := ""
	if hasMore {
		cursor, err = pagination.MakeCursor(ctx, l.s.cursorEncryptor, l)
		if err != nil {
			return pagination.PageResult[Namespace]{Error: err}
		}
	}

	return pagination.PageResult[Namespace]{
		HasMore:  hasMore,
		Results:  page,
		Cursor:   cursor,
		Position: position,
	}
}

func (l *listNamespacesFilters) FetchPage(ctx context.Context) pagination.PageResult[Namespace] {
	return l.fetchPage(ctx)
}

func (l *listNamespacesFilters) Enumerate(
	ctx context.Context,
	callback pagination.EnumerateCallback[Namespace],
) error {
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

// UpdateNamespaceLabels replaces all labels on a namespace within a single transaction.
// Unlike PutNamespaceLabels, this does a full replacement rather than a merge.
// A change to the namespace's effective labels is recorded in the resource
// change outbox in the same transaction, which drives carry-forward propagation.
func (s *service) UpdateNamespaceLabels(
	ctx context.Context,
	path string,
	labels map[string]string,
) (*Namespace, error) {
	if path == "" {
		return nil, errors.New("namespace path is required")
	}

	if labels != nil {
		if err := smeta.ValidateUserLabels(labels); err != nil {
			return nil, fmt.Errorf("invalid labels: %w", err)
		}
	}

	var result *Namespace

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		ns, err := s.getNamespaceByPathForWrite(ctx, tx, path)
		if err != nil {
			return err
		}

		merged, now, err := s.replaceUserLabelsInTableTx(
			ctx,
			tx,
			NamespacesTable,
			sq.Eq{
				"path":       path,
				"deleted_at": nil,
			},
			ns.Labels,
			Labels(labels),
		)
		if err != nil {
			return err
		}

		// Descendants carry this namespace's labels forward, so record the
		// change for the label propagation subscriber.
		if err := changes.recordLabelsChange(
			ResourceChangeKindNamespace,
			apid.Nil,
			path,
			ns.Labels,
			merged,
		); err != nil {
			return err
		}

		ns.Labels = merged
		ns.UpdatedAt = now
		result = ns
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// PutNamespaceLabels adds or updates the specified labels on a namespace within a single transaction.
// Existing labels not in the provided map are preserved.
// A change to the namespace's effective labels is recorded in the resource
// change outbox in the same transaction, which drives carry-forward propagation.
func (s *service) PutNamespaceLabels(ctx context.Context, path string, labels map[string]string) (*Namespace, error) {
	if path == "" {
		return nil, errors.New("namespace path is required")
	}

	if len(labels) == 0 {
		return s.GetNamespace(ctx, path)
	}

	if err := smeta.ValidateUserLabels(labels); err != nil {
		return nil, fmt.Errorf("invalid labels: %w", err)
	}

	var result *Namespace

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		ns, err := s.getNamespaceByPathForWrite(ctx, tx, path)
		if err != nil {
			return err
		}

		mergedLabels, now, err := s.putLabelsInTableTx(
			ctx,
			tx,
			NamespacesTable,
			sq.Eq{
				"path":       path,
				"deleted_at": nil,
			},
			ns.Labels,
			labels,
		)
		if err != nil {
			return err
		}

		// Descendants carry this namespace's labels forward, so record the
		// change for the label propagation subscriber.
		if err := changes.recordLabelsChange(
			ResourceChangeKindNamespace,
			apid.Nil,
			path,
			ns.Labels,
			mergedLabels,
		); err != nil {
			return err
		}

		ns.Labels = mergedLabels
		ns.UpdatedAt = now
		result = ns
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// DeleteNamespaceLabels removes the specified label keys from a namespace within a single transaction.
// Keys that don't exist are ignored.
// A change to the namespace's effective labels is recorded in the resource
// change outbox in the same transaction, which drives carry-forward propagation.
func (s *service) DeleteNamespaceLabels(ctx context.Context, path string, keys []string) (*Namespace, error) {
	if path == "" {
		return nil, errors.New("namespace path is required")
	}

	if len(keys) == 0 {
		return s.GetNamespace(ctx, path)
	}

	if err := smeta.ValidateUserLabelDeletionKeys(keys); err != nil {
		return nil, fmt.Errorf("invalid label keys: %w", err)
	}

	var result *Namespace

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		ns, err := s.getNamespaceByPathForWrite(ctx, tx, path)
		if err != nil {
			return err
		}

		remainingLabels, now, err := s.deleteLabelsInTableTx(
			ctx,
			tx,
			NamespacesTable,
			sq.Eq{
				"path":       path,
				"deleted_at": nil,
			},
			ns.Labels,
			keys,
		)
		if err != nil {
			return err
		}

		// Descendants carry this namespace's labels forward, so record the
		// change for the label propagation subscriber.
		if err := changes.recordLabelsChange(
			ResourceChangeKindNamespace,
			apid.Nil,
			path,
			ns.Labels,
			remainingLabels,
		); err != nil {
			return err
		}

		ns.Labels = remainingLabels
		ns.UpdatedAt = now
		result = ns
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// UpdateNamespaceAnnotations replaces all annotations on a namespace within a single transaction.
func (s *service) UpdateNamespaceAnnotations(
	ctx context.Context,
	path string,
	annotations map[string]string,
) (*Namespace, error) {
	if path == "" {
		return nil, errors.New("namespace path is required")
	}

	if annotations != nil {
		if err := smeta.ValidateAnnotations(annotations); err != nil {
			return nil, fmt.Errorf("invalid annotations: %w", err)
		}
	}

	var result *Namespace

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		ns, err := s.getNamespaceByPathForWrite(ctx, tx, path)
		if err != nil {
			return err
		}

		now, err := s.updateAnnotationsInTableTx(
			ctx,
			tx,
			NamespacesTable,
			sq.Eq{
				"path":       path,
				"deleted_at": nil,
			},
			Annotations(annotations),
		)
		if err != nil {
			return err
		}

		if err := changes.recordAnnotationsChange(
			ResourceChangeKindNamespace,
			apid.Nil,
			path,
			ns.Annotations,
			annotations,
		); err != nil {
			return err
		}

		ns.Annotations = annotations
		ns.UpdatedAt = now
		result = ns
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// PutNamespaceAnnotations adds or updates the specified annotations on a namespace within a single transaction.
func (s *service) PutNamespaceAnnotations(
	ctx context.Context,
	path string,
	annotations map[string]string,
) (*Namespace, error) {
	if path == "" {
		return nil, errors.New("namespace path is required")
	}

	if len(annotations) == 0 {
		return s.GetNamespace(ctx, path)
	}

	if err := smeta.ValidateAnnotations(annotations); err != nil {
		return nil, fmt.Errorf("invalid annotations: %w", err)
	}

	var result *Namespace

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		ns, err := s.getNamespaceByPathForWrite(ctx, tx, path)
		if err != nil {
			return err
		}

		mergedAnnotations, now, err := s.putAnnotationsInTableTx(
			ctx,
			tx,
			NamespacesTable,
			sq.Eq{
				"path":       path,
				"deleted_at": nil,
			},
			annotations,
		)
		if err != nil {
			return err
		}

		if err := changes.recordAnnotationsChange(ResourceChangeKindNamespace, apid.Nil, path, ns.Annotations, mergedAnnotations); err != nil {
			return err
		}

		ns.Annotations = mergedAnnotations
		ns.UpdatedAt = now
		result = ns
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// DeleteNamespaceAnnotations removes the specified annotation keys from a namespace within a single transaction.
func (s *service) DeleteNamespaceAnnotations(
	ctx context.Context,
	path string,
	keys []string,
) (*Namespace, error) {
	if path == "" {
		return nil, errors.New("namespace path is required")
	}

	if len(keys) == 0 {
		return s.GetNamespace(ctx, path)
	}

	var result *Namespace

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		ns, err := s.getNamespaceByPathForWrite(ctx, tx, path)
		if err != nil {
			return err
		}

		remainingAnnotations, now, err := s.deleteAnnotationsInTableTx(
			ctx,
			tx,
			NamespacesTable,
			sq.Eq{
				"path":       path,
				"deleted_at": nil,
			},
			keys,
		)
		if err != nil {
			return err
		}

		if err := changes.recordAnnotationsChange(
			ResourceChangeKindNamespace,
			apid.Nil,
			path,
			ns.Annotations,
			remainingAnnotations,
		); err != nil {
			return err
		}

		ns.Annotations = remainingAnnotations
		ns.UpdatedAt = now
		result = ns
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// NamespaceEncryptionTarget holds the fields needed by the background job that computes
// and caches the target data encryption key for each namespace.
type NamespaceEncryptionTarget struct {
	Path                      string
	Depth                     uint64
	KeyId                     *apid.ID
	TargetDataEncryptionKeyId *apid.ID
}

// NamespaceTargetDataEncryptionKeyUpdate carries an update to set the target data
// encryption key for a specific namespace.
type NamespaceTargetDataEncryptionKeyUpdate struct {
	Path                      string
	TargetDataEncryptionKeyId apid.ID
}

func (s *service) EnumerateNamespaceEncryptionTargets(
	ctx context.Context,
	callback func(targets []NamespaceEncryptionTarget, lastPage bool) (
		updates []NamespaceTargetDataEncryptionKeyUpdate,
		keepGoing pagination.KeepGoing,
		err error,
	),
) error {
	const pageSize = 100
	var lastDepth uint64
	var lastPath string
	hasCursor := false

	for {
		query := s.sq.
			Select("path", "depth", "key_id", "target_data_encryption_key_id").
			From(NamespacesTable).
			Where(sq.Eq{"deleted_at": nil}).
			OrderBy("depth, path").
			Limit(pageSize + 1)
		if hasCursor {
			query = query.Where(sq.Or{
				sq.Gt{"depth": lastDepth},
				sq.And{
					sq.Eq{"depth": lastDepth},
					sq.Gt{"path": lastPath},
				},
			})
		}

		rows, err := query.RunWith(s.db).Query()
		if err != nil {
			return err
		}

		var results []NamespaceEncryptionTarget
		for rows.Next() {
			var r NamespaceEncryptionTarget
			if err := rows.Scan(&r.Path, &r.Depth, &r.KeyId, &r.TargetDataEncryptionKeyId); err != nil {
				rows.Close()
				return err
			}
			results = append(results, r)
		}
		rows.Close()

		lastPage := len(results) <= pageSize
		if len(results) > pageSize {
			results = results[:pageSize]
		}

		updates, keepGoing, err := callback(results, lastPage)
		if err != nil {
			return err
		}

		// Apply updates
		if len(updates) > 0 {
			now := apctx.GetClock(ctx).Now()
			for _, u := range updates {
				_, err := s.sq.
					Update(NamespacesTable).
					Set("target_data_encryption_key_id", u.TargetDataEncryptionKeyId).
					Set("target_data_encryption_key_updated_at", now).
					Set("updated_at", now).
					Where(sq.Eq{"path": u.Path}).
					RunWith(s.db).
					Exec()
				if err != nil {
					return fmt.Errorf("failed to update target data encryption key for namespace '%s': %w", u.Path, err)
				}
			}
		}

		if keepGoing == pagination.Stop || lastPage {
			break
		}

		last := results[len(results)-1]
		lastDepth = last.Depth
		lastPath = last.Path
		hasCursor = true
	}

	return nil
}

func (s *service) ListNamespacesBuilder() ListNamespacesBuilder {
	return &listNamespacesFilters{
		s: s,
	}
}

func (s *service) ListNamespacesFromCursor(
	ctx context.Context,
	cursor string,
) (ListNamespacesExecutor, error) {
	b := &listNamespacesFilters{
		s: s,
	}

	return b.FromCursor(ctx, cursor)
}
