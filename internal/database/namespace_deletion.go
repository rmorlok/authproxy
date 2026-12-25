package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/google/uuid"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
)

// NamespaceDeletion identifies one accepted subtree deletion. Workers use ID
// to distinguish it from a later deletion of a newly provisioned path.
type NamespaceDeletion struct {
	ID       string
	Root     string
	Deadline time.Time // Shared by all claimed paths, including across restarts.
}

// BeginNamespaceDeletion marks a live subtree destroying and records its state
// changes atomically. A retry, including one for a covered descendant, returns
// the original operation. Previously claimed branches keep their own deadlines.
//
// validate runs inside the transaction on every request, even a retry. It gets
// the sorted, unfiltered paths including the target and resource owners without
// a namespace row. It must not perform I/O or reenter the database. Returning
// an error aborts the operation. A missing or deleted target returns ErrNotFound.
func (s *service) BeginNamespaceDeletion(
	ctx context.Context,
	path string,
	grace time.Duration,
	validate func(paths []string) error,
) (*NamespaceDeletion, error) {
	if err := namespace.ValidatePath(path); err != nil {
		return nil, err
	}
	if path == namespace.Root {
		return nil, ErrProtected
	}
	if validate == nil || grace < time.Microsecond {
		return nil, errors.New("namespace deletion requires a scope validator and a positive grace period")
	}

	var operation *NamespaceDeletion
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		scope, err := s.lockNamespaceDeletionScope(ctx, tx, path)
		if err != nil {
			return err
		}
		if err := validate(scope.paths); err != nil {
			return err
		}
		// Check permission before reporting a conflict in a hidden branch.
		if scope.protected {
			return ErrProtected
		}
		if existing := scope.owner(path); existing != nil {
			operation = existing
			return nil
		}

		now := apctx.GetNowUtcMicrosecond(ctx)
		operation = &NamespaceDeletion{
			ID:       uuid.NewString(),
			Root:     path,
			Deadline: now.Add(grace).Truncate(time.Microsecond),
		}
		changed, err := changes.updateAndRecordEach(
			s.sq.Update(NamespacesTable).
				Set("state", NamespaceStateDestroying).
				Set("deletion_id", operation.ID).
				Set("deletion_root", operation.Root).
				Set("deletion_deadline", operation.Deadline).
				Set("updated_at", now).
				Where(sq.Eq{"state": NamespaceStateActive, "deleted_at": nil}).
				Where(namespaceMatcherCondition("path", path+namespace.WildcardSuffix)),
			ResourceChangeKindNamespace, ResourceChangeAspectState,
		)
		if err != nil {
			return err
		}
		// All existing rows are locked. A count mismatch means a writer added
		// a namespace outside the validated snapshot. Roll back its claim too.
		if changed != scope.active {
			return fmt.Errorf("namespace deletion scope changed: %w", ErrViolation)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return operation, nil
}

// namespaceDeletionScope tracks the decision for one locked subtree. Roots
// include ancestors so a request inside an existing deletion can find its
// owner. Only paths at or below the target participate in authorization.
type namespaceDeletionScope struct {
	target    string
	roots     map[string]*NamespaceDeletion
	paths     []string
	active    int
	protected bool
}

// owner returns the closest live operation covering path, even if a legacy
// deletion left a gap in the namespace tree. Root itself cannot be deleted.
func (scope *namespaceDeletionScope) owner(path string) *NamespaceDeletion {
	for path != namespace.Root {
		if op := scope.roots[path]; op != nil {
			return op
		}
		path = namespace.ParentPath(path)
	}
	return nil
}

// observe visits live rows in ancestor-first order. A claimed row must lead
// back to a live operation root with matching metadata. Joining a stale claim
// would leave the parent waiting for a workflow that can never run.
func (scope *namespaceDeletionScope) observe(n *Namespace) {
	inScope := namespace.IsSameOrChild(scope.target, n.Path)
	if inScope {
		scope.paths = append(scope.paths, n.Path)
	}
	if n.State == NamespaceStateActive {
		// A new row under an existing claim cannot inherit its authorization.
		if n.DeletionID != nil || n.DeletionRoot != nil || n.DeletionDeadline != nil || scope.owner(n.Path) != nil {
			scope.protected = true
		}
		if inScope {
			scope.active++
		}
		return
	}
	if n.State != NamespaceStateDestroying || n.DeletionID == nil || *n.DeletionID == "" ||
		n.DeletionDeadline == nil || n.DeletionRoot == nil || *n.DeletionRoot == namespace.Root {
		scope.protected = true
		return
	}
	if n.Path == *n.DeletionRoot {
		scope.roots[n.Path] = &NamespaceDeletion{ID: *n.DeletionID, Root: n.Path, Deadline: *n.DeletionDeadline}
		return
	}
	owner := scope.owner(n.Path)
	if owner == nil || owner.Root != *n.DeletionRoot || owner.ID != *n.DeletionID || !owner.Deadline.Equal(*n.DeletionDeadline) {
		scope.protected = true
	}
}

// lockNamespaceDeletionScope serializes overlapping requests without making
// unrelated PostgreSQL branches contend for an exclusive lock on root.
func (s *service) lockNamespaceDeletionScope(ctx context.Context, tx *sql.Tx, path string) (*namespaceDeletionScope, error) {
	scope := &namespaceDeletionScope{target: path, roots: make(map[string]*NamespaceDeletion)}
	share := ""
	if s.cfg.GetProvider() == config.DatabaseProviderPostgres {
		share = "FOR SHARE"
	} else {
		// SQLite has one writer. A neutral first write avoids racing a deferred
		// read transaction's upgrade to a write lock.
		if _, err := s.sq.Update(NamespacesTable).
			Set("state", sq.Expr("state")).
			Where(sq.Eq{"path": path, "deleted_at": nil}).
			RunWith(tx).ExecContext(ctx); err != nil {
			return nil, err
		}
	}
	// Lock every live ancestor, including those above a missing intermediate
	// row, before taking the exclusive writer lock on the target.
	ancestors := namespace.SplitPathToPrefixes(namespace.ParentPath(path))
	if err := s.scanNamespaceDeletionRows(ctx, tx, scope, sq.Eq{"path": ancestors}, share); err != nil {
		return nil, err
	}
	if _, err := s.getNamespaceByPathForWrite(ctx, tx, path); err != nil {
		return nil, err
	}

	// Use a fresh snapshot so children committed while we waited participate
	// in both authorization and the update.
	matcher := path + namespace.WildcardSuffix
	if err := s.scanNamespaceDeletionRows(ctx, tx, scope, namespaceMatcherCondition("path", matcher), s.rowWriteLock()); err != nil {
		return nil, err
	}
	// Older writes can leave a live resource at a path with no namespace row.
	owners, err := s.namespaceResourceOwners(ctx, tx, matcher)
	if err != nil {
		return nil, err
	}
	scope.paths = append(scope.paths, owners...)
	slices.Sort(scope.paths)
	scope.paths = slices.Compact(scope.paths)
	return scope, nil
}

// scanNamespaceDeletionRows locks and inspects one set of live paths in a
// consistent parent-first order, reading only the lifecycle columns.
func (s *service) scanNamespaceDeletionRows(
	ctx context.Context, tx *sql.Tx, scope *namespaceDeletionScope, condition sq.Sqlizer, lock string,
) error {
	rows, err := s.sq.Select("path", "state", "deletion_id", "deletion_root", "deletion_deadline").
		From(NamespacesTable).
		Where(sq.Eq{"deleted_at": nil}).
		Where(condition).
		OrderBy("depth", "path").
		Suffix(lock).
		RunWith(tx).QueryContext(ctx)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var n Namespace
		if err := rows.Scan(&n.Path, &n.State, &n.DeletionID, &n.DeletionRoot, &n.DeletionDeadline); err != nil {
			return err
		}
		scope.observe(&n)
	}
	return rows.Err()
}

// namespaceResourceOwners finds the distinct live resource paths in one
// query. Only the namespace column is read, even for encrypted resources.
func (s *service) namespaceResourceOwners(ctx context.Context, tx *sql.Tx, matcher string) ([]string, error) {
	selectOwners := func(table string) sq.SelectBuilder {
		return s.sq.Select("namespace").PlaceholderFormat(sq.Question).From(table).
			Where(sq.Eq{"deleted_at": nil}).
			Where(namespaceMatcherCondition("namespace", matcher))
	}
	query := selectOwners(ActorTable)
	for _, table := range []string{
		ConnectionsTable, ConnectorsTable, KeysTable, RateLimitsTable,
		ToolsTable, ToolSetsTable, NotificationsTable,
	} {
		query = query.SuffixExpr(sq.ConcatExpr("UNION ", selectOwners(table)))
	}
	// Number placeholders only after combining every SELECT.
	rows, err := query.PlaceholderFormat(s.cfg.GetPlaceholderFormat()).RunWith(tx).QueryContext(ctx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}
