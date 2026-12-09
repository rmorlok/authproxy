package database

import (
	"context"
	"errors"
	"fmt"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apid"
)

// toolSetBindingCleanupPageSize bounds the identities held between cleanup
// queries. Each page is closed before retirement begins so SQLite needs no
// read-to-write upgrade and a database connection is available for each write.
const toolSetBindingCleanupPageSize = 100

// toolSetBindingCleanupCandidate captures only the identity and epoch needed
// to retire one assignment. Retirement rechecks parent liveness under the
// existing membership locks.
type toolSetBindingCleanupCandidate struct {
	id    apid.ID // Immutable binding lifetime; a recreated pair gets another ID.
	epoch uint64  // Captured inventory/removal fence, checked by retirement.
}

// RetireToolSetBindingsWithDeletedParents retires live bindings whose ToolSet
// or connection has been soft-deleted, including their generated inventory.
// Each retirement reuses the parent locks and epoch check in
// DeleteToolSetBinding, retaining the generated Tools' revision history.
//
// The return count includes only retirements committed by this call. Missing
// rows are harmless when another cleanup or hard purge wins the race. Other
// row failures do not prevent later independent bindings from being processed;
// the returned error retains the failed-attempt count and first cause for a
// retry. Query errors and cancellation stop the pass and preserve its
// committed count.
// Parents deleted behind a page's position are handled by a subsequent pass.
func (s *service) RetireToolSetBindingsWithDeletedParents(ctx context.Context) (int64, error) {
	var retired, failed int64
	var firstFailure error
	// finishError keeps diagnostic memory bounded even if every row fails.
	finishError := func(err error) error {
		if firstFailure == nil {
			return err
		}
		return errors.Join(fmt.Errorf("toolset binding retirements failed %d times: %w", failed, firstFailure), err)
	}

	// Separate joins let each query use its parent's deletion index and the
	// binding's parent index. They avoid an OR spanning both parent tables.
	// A binding with two deleted parents is absent from the second pass after
	// successful retirement, so it is never counted twice.
	for _, parent := range []struct {
		table         string
		bindingColumn string
	}{
		{ToolSetsTable, "tool_set_id"},
		{ConnectionsTable, "connection_id"},
	} {
		var after apid.ID
		for {
			if err := ctx.Err(); err != nil {
				return retired, finishError(err)
			}
			page, err := s.listToolSetBindingsWithDeletedParent(ctx, parent.table, parent.bindingColumn, after)
			if err != nil {
				return retired, finishError(fmt.Errorf("list toolset bindings with deleted parents: %w", err))
			}
			for _, binding := range page {
				if err := ctx.Err(); err != nil {
					return retired, finishError(err)
				}
				err := s.DeleteToolSetBinding(ctx, binding.id, binding.epoch, 0)
				switch {
				case err == nil:
					retired++
				case errors.Is(err, ErrNotFound):
					// Another retirement or parent purge already removed it.
				default:
					if contextErr := ctx.Err(); contextErr != nil {
						return retired, finishError(contextErr)
					}
					failed++
					if firstFailure == nil {
						firstFailure = fmt.Errorf("binding %s: %w", binding.id, err)
					}
				}
			}
			if len(page) < toolSetBindingCleanupPageSize {
				break
			}
			// Advance past failures too: a bad early binding must not starve
			// unrelated rows. Failed bindings remain candidates for a retry.
			after = page[len(page)-1].id
		}
	}
	return retired, finishError(ctx.Err())
}

// listToolSetBindingsWithDeletedParent reads one key-ordered cleanup page for
// a fixed parent table and binding foreign-key column. Both SQL identifiers
// come only from the two trusted callers above, never from request input.
// Live-parent management listings deliberately cannot supply these candidates.
func (s *service) listToolSetBindingsWithDeletedParent(
	ctx context.Context,
	parentTable, bindingColumn string,
	after apid.ID,
) ([]toolSetBindingCleanupCandidate, error) {
	query := s.sq.
		Select("b.id", "b.epoch").
		From(parentTable + " p").
		Join(ToolSetBindingsTable + " b ON b." + bindingColumn + " = p.id").
		Where(sq.NotEq{"p.deleted_at": nil}).
		Where(sq.Eq{"b.deleted_at": nil}).
		OrderBy("b.id ASC").
		Limit(toolSetBindingCleanupPageSize)
	if !after.IsNil() {
		query = query.Where(sq.Gt{"b.id": after})
	}
	rows, err := query.RunWith(s.db).QueryContext(ctx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	page := make([]toolSetBindingCleanupCandidate, 0, toolSetBindingCleanupPageSize)
	for rows.Next() {
		var binding toolSetBindingCleanupCandidate
		if err := rows.Scan(&binding.id, &binding.epoch); err != nil {
			return nil, err
		}
		page = append(page, binding)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return page, nil
}
