package database

import (
	"errors"
	"fmt"
	"strings"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

// defaultListPageSize is the page size of a listing whose caller did not set a limit.
const defaultListPageSize = 100

// listPaging owns how a listing moves through its rows: the page size, and the order
// and position of the walk. F is the listing's order-by field type.
//
// A listing walks in one of two modes:
//   - Offset: rows in the caller's order, or the listing's default order, skipping
//     Offset rows. Removing rows during the walk shifts the ones after them under the
//     offset, so an offset walk that deletes or repairs what it visits skips rows.
//   - Key: rows in order of a unique, immutable key, after the key in After. The
//     position stays exact while rows are updated or leave the listing.
//
// Key mode is chosen by resumeAfter, and by startEnumerate when the caller chose no
// order. It cannot be combined with a caller-chosen order; validate reports that.
//
// It is embedded in list filters, so its fields join the encrypted cursor payload
// with their JSON names unchanged, and a cursor keeps the mode it was taken in.
type listPaging[F ~string] struct {
	// LimitVal is the original page size saved in the continuation token. Zero
	// selects defaultListPageSize when the query is built.
	LimitVal uint64 `json:"limit"`
	// limitOverride, when non-zero, overrides LimitVal for this request only
	// without overwriting the saved original LimitVal in the next token.
	limitOverride uint64 `json:"-"`
	// Offset is the number of rows already returned in offset mode. Unused in key mode.
	Offset uint64 `json:"offset"`
	// OrderByFieldVal is the caller-chosen order column, or nil for the default order.
	OrderByFieldVal *F `json:"orderByField"`
	// OrderByVal is the direction of OrderByFieldVal.
	OrderByVal *pagination.OrderBy `json:"orderBy"`
	// Keyset selects key mode.
	Keyset bool `json:"keyset,omitempty"`
	// After is the key of the last row returned in key mode, or empty before the
	// first row.
	After string `json:"afterKey,omitempty"`
}

// setLimit sets the page size. Zero or less selects the default.
func (p *listPaging[F]) setLimit(limit int32) {
	if limit < 0 {
		limit = 0
	}
	p.LimitVal = uint64(limit)
}

// overrideLimit overrides the page size for the current request without
// changing LimitVal, so later continuations without an explicit limit fall
// back to the original page size. Non-positive values are ignored.
func (p *listPaging[F]) overrideLimit(limit int32) {
	if limit > 0 {
		p.limitOverride = uint64(limit)
	}
}

// effectiveLimit resolves LimitVal to defaultListPageSize when unset and
// returns limitOverride when set for this request.
func (p *listPaging[F]) effectiveLimit() uint64 {
	if p.LimitVal == 0 {
		p.LimitVal = defaultListPageSize
	}
	if p.limitOverride > 0 {
		return p.limitOverride
	}
	return p.LimitVal
}

// setOrder sets the caller-chosen order. Callers validate field against the
// listing's allowed fields first.
func (p *listPaging[F]) setOrder(field F, by pagination.OrderBy) {
	p.OrderByFieldVal = &field
	p.OrderByVal = &by
}

// resumeAfter selects key mode, continuing after position. An empty position starts
// at the beginning.
func (p *listPaging[F]) resumeAfter(position string) {
	p.Keyset = true
	p.After = position
}

// startEnumerate selects key mode for an Enumerate call unless the caller chose an
// order, or the listing is already partway through its pages by offset, as a listing
// resumed from an offset cursor is. Key mode keeps writes made during the walk from
// moving its position.
func (p *listPaging[F]) startEnumerate() {
	if p.Offset == 0 && p.OrderByFieldVal == nil {
		p.Keyset = true
	}
}

// validate rejects key mode combined with a caller-chosen order, because a key
// position is meaningless in any other order. The error wraps ErrInvalidListQuery.
func (p *listPaging[F]) validate() error {
	if p.Keyset && p.OrderByFieldVal != nil {
		return fmt.Errorf("%w: %w", ErrInvalidListQuery, errors.New("a resume position cannot be combined with an explicit order"))
	}
	return nil
}

// apply adds paging to q. It fetches one row more than the page size so nextPage can
// tell whether more rows follow, defaulting the page size first if unset.
//
// In key mode it orders by keyColumn and restricts to rows after the position;
// keyColumn must be unique and immutable, and unqualified or qualified to match the
// query. In offset mode it orders by the caller's field, then by keyColumn in the same
// direction to break ties, and skips Offset rows. When the caller chose no order it
// uses defaultOrder, or keyColumn ascending when defaultOrder is empty, so every
// listing has a total, stable order and offset pages neither repeat nor skip rows
// while the data is unchanged.
func (p *listPaging[F]) apply(q sq.SelectBuilder, keyColumn string, defaultOrder ...string) sq.SelectBuilder {
	return p.applyOrdered(q, keyColumn, func(field F, direction string) []string {
		clauses := []string{fmt.Sprintf("%s %s", string(field), direction)}
		if !sameColumn(string(field), keyColumn) {
			clauses = append(clauses, fmt.Sprintf("%s %s", keyColumn, direction))
		}
		return clauses
	}, defaultOrder...)
}

// sameColumn reports whether two column references name the same column, ignoring
// a table qualifier on either, such as "id" and "c.id".
func sameColumn(a, b string) bool {
	unqualified := func(col string) string {
		if i := strings.LastIndex(col, "."); i >= 0 {
			return col[i+1:]
		}
		return col
	}
	return unqualified(a) == unqualified(b)
}

// applyOrdered is apply for a listing whose order fields do not name a column of the
// query directly, such as one that joins tables or orders by a computed expression.
// In offset mode with a caller-chosen order, it orders by the clauses orderClauses
// returns for the field and its direction ("ASC" or "DESC"); those clauses must break
// ties themselves, usually with keyColumn. Key mode and the default order behave as
// in apply.
func (p *listPaging[F]) applyOrdered(
	q sq.SelectBuilder,
	keyColumn string,
	orderClauses func(field F, direction string) []string,
	defaultOrder ...string,
) sq.SelectBuilder {
	limit := p.effectiveLimit()
	q = q.Limit(limit + 1)

	if p.Keyset {
		if p.After != "" {
			q = q.Where(sq.Gt{keyColumn: p.After})
		}
		return q.OrderBy(keyColumn + " ASC")
	}

	switch {
	case p.OrderByFieldVal != nil:
		q = q.OrderBy(orderClauses(*p.OrderByFieldVal, p.OrderByVal.String())...)
	case len(defaultOrder) > 0:
		q = q.OrderBy(defaultOrder...)
	default:
		q = q.OrderBy(keyColumn + " ASC")
	}
	return q.Offset(p.Offset)
}

// nextPage takes the rows fetched by a query built with apply and moves p past them.
// It returns the rows to hand back, whether more rows follow, and in key mode the
// position to resume from, read from the last row with key. An empty page leaves the
// position unchanged, so a listing that ran out of rows still reports where it
// stopped. Offset mode returns an empty position.
//
// It is a function rather than a method because Go methods cannot take the row type
// as a type parameter.
func nextPage[F ~string, T any](p *listPaging[F], rows []T, key func(T) string) (page []T, hasMore bool, position string) {
	limit := p.effectiveLimit()
	hasMore = uint64(len(rows)) > limit
	page = rows
	if hasMore {
		page = rows[:limit]
	}

	if !p.Keyset {
		p.Offset += uint64(len(page))
		return page, hasMore, ""
	}

	if len(page) > 0 {
		p.After = key(page[len(page)-1])
	}
	return page, hasMore, p.After
}
