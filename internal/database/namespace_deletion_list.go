package database

import (
	"context"
	"errors"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
)

// NamespaceDeletionPageSize bounds each recovery or cleanup scan.
const NamespaceDeletionPageSize = 100

// namespaceDeletionRoots selects only live operation roots. Both scans must
// ignore legacy destroying rows without an operation and completed roots.
func (s *service) namespaceDeletionRoots() sq.SelectBuilder {
	return s.sq.Select().
		From(NamespacesTable + " r").
		Where(sq.Eq{"r.state": NamespaceStateDestroying, "r.deleted_at": nil}).
		Where("r.deletion_root = r.path").
		Where(sq.NotEq{"r.path": namespace.Root, "r.deletion_id": "", "r.deletion_deadline": nil}).
		Limit(NamespaceDeletionPageSize)
}

// ListNamespaceDeletionRoots returns pending operations in path order after
// the exclusive root path. An empty under scans all roots for recovery. A
// nonempty under selects only strictly nested operations that must finish
// before that namespace can be finalized.
func (s *service) ListNamespaceDeletionRoots(
	ctx context.Context,
	under, after string,
) ([]NamespaceDeletion, error) {
	query := s.namespaceDeletionRoots().
		Columns("r.deletion_id", "r.path", "r.deletion_deadline").
		Where(sq.Gt{"r.path": after}).
		OrderBy("r.path")
	if under != "" {
		if err := namespace.ValidatePath(under); err != nil {
			return nil, err
		}
		query = query.Where(namespaceMatcherCondition("r.path", under+namespace.WildcardSuffix)).
			Where(sq.NotEq{"r.path": under})
	}

	rows, err := query.RunWith(s.db).QueryContext(ctx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var page []NamespaceDeletion
	for rows.Next() {
		var op NamespaceDeletion
		if err := rows.Scan(&op.ID, &op.Root, &op.Deadline); err != nil {
			return nil, err
		}
		page = append(page, op)
	}
	return page, rows.Err()
}

// ListNamespaceDeletionLeaves returns the operation's live namespaces with no
// live descendants, in path order after the exclusive path. Start a fresh walk
// after draining a pass, as newly eligible parents may precede the cursor.
func (s *service) ListNamespaceDeletionLeaves(
	ctx context.Context,
	deletionID, after string,
) ([]string, error) {
	if deletionID == "" {
		return nil, errors.New("namespace deletion ID is required")
	}

	// In byte order, [path + ".", path + "/") contains exactly the strict
	// descendants. This allows an indexed range check per candidate without
	// LIKE's underscore wildcards or case folding. SQLite defaults to binary.
	childPath := "child.path"
	if s.cfg.GetProvider() == config.DatabaseProviderPostgres {
		childPath += ` COLLATE "C"`
	}
	// A live descendant blocks the parent even if it belongs to an earlier
	// deletion or its immediate parent has already disappeared.
	descendants := s.sq.Select("1").
		From(NamespacesTable + " child").
		Where(sq.Eq{"child.deleted_at": nil}).
		Where(childPath + " >= n.path || '.' AND " + childPath + " < n.path || '/'")

	// Require the live owner to match the candidate's complete operation.
	// A stale row cannot authorize cleanup after the root has disappeared.
	rows, err := s.namespaceDeletionRoots().
		Column("n.path").
		Join(NamespacesTable + " n ON n.deletion_root = r.path" +
			" AND n.deletion_id = r.deletion_id AND n.deletion_deadline = r.deletion_deadline").
		Where(sq.Eq{"n.deletion_id": deletionID, "n.state": NamespaceStateDestroying, "n.deleted_at": nil}).
		Where("(n.path = r.path OR substr(n.path, 1, length(r.path) + 1) = r.path || '.')").
		Where(sq.Expr("NOT EXISTS (?)", descendants)).
		Where(sq.Gt{"n.path": after}).
		OrderBy("n.path").
		RunWith(s.db).QueryContext(ctx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var page []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		page = append(page, path)
	}
	return page, rows.Err()
}
