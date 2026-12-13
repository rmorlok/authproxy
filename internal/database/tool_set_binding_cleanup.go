package database

import (
	"context"
	"fmt"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apid"
)

// ToolSetBindingCleanupPageSize bounds the identities held between cleanup
// queries. The reader closes each page before the caller starts retirement.
const ToolSetBindingCleanupPageSize = 100

// ToolSetBindingCleanupCandidate identifies an assignment whose parent is
// soft-deleted. DeleteToolSetBinding rechecks its epoch and parent liveness.
type ToolSetBindingCleanupCandidate struct {
	Id    apid.ID // Immutable binding lifetime, distinct from a recreated pair.
	Epoch uint64  // Epoch observed when selecting this retirement candidate.
}

// ListToolSetBindingsWithDeletedParent reads a page of live bindings with a
// soft-deleted parent of the requested kind. A nil parentID searches all
// deleted parents of that kind. Use the last binding ID as the exclusive
// position for the next page. A parent that is live or absent yields no rows.
func (s *service) ListToolSetBindingsWithDeletedParent(
	ctx context.Context,
	parentKind ResourceChangeKind,
	parentID, after apid.ID,
) ([]ToolSetBindingCleanupCandidate, error) {
	var parentTable, bindingColumn string
	var parentPrefix apid.Prefix
	switch parentKind {
	case ResourceChangeKindToolSet:
		parentTable, bindingColumn, parentPrefix = ToolSetsTable, "tool_set_id", apid.PrefixToolSet
	case ResourceChangeKindConnection:
		parentTable, bindingColumn, parentPrefix = ConnectionsTable, "connection_id", apid.PrefixConnection
	default:
		return nil, fmt.Errorf("unsupported toolset binding parent kind %q", parentKind)
	}

	if err := parentID.ValidatePrefix(parentPrefix); err != nil {
		return nil, fmt.Errorf("invalid toolset binding parent id: %w", err)
	}
	if err := after.ValidatePrefix(apid.PrefixToolSetBinding); err != nil {
		return nil, fmt.Errorf("invalid toolset binding cleanup position: %w", err)
	}

	// Join only the requested parent type so the query can use its deletion
	// index and the binding's parent index. SQL identifiers are selected above.
	query := s.sq.
		Select("b.id", "b.epoch").
		From(parentTable + " p").
		Join(ToolSetBindingsTable + " b ON b." + bindingColumn + " = p.id").
		Where(sq.NotEq{"p.deleted_at": nil}).
		Where(sq.Eq{"b.deleted_at": nil}).
		OrderBy("b.id ASC").
		Limit(ToolSetBindingCleanupPageSize)
	if !parentID.IsNil() {
		query = query.Where(sq.Eq{"p.id": parentID})
	}
	if !after.IsNil() {
		query = query.Where(sq.Gt{"b.id": after})
	}

	rows, err := query.RunWith(s.db).QueryContext(ctx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	page := make([]ToolSetBindingCleanupCandidate, 0, ToolSetBindingCleanupPageSize)
	for rows.Next() {
		var binding ToolSetBindingCleanupCandidate
		if err := rows.Scan(&binding.Id, &binding.Epoch); err != nil {
			return nil, err
		}
		page = append(page, binding)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	
	return page, nil
}
