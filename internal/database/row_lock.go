package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/schema/config"
)

// rowLockMode specifies the PostgreSQL row lock held until the transaction
// ends. SQLite serializes writers at the database level for all three modes.
type rowLockMode string

const (
	// rowLockForShare lets readers share a stable parent while blocking writes.
	rowLockForShare rowLockMode = "FOR SHARE"
	// rowLockForNoKeyUpdate excludes other writers but allows foreign key references.
	rowLockForNoKeyUpdate rowLockMode = "FOR NO KEY UPDATE"
	// rowLockForUpdate also blocks new foreign key references to the row.
	rowLockForUpdate rowLockMode = "FOR UPDATE"
)

// optionalRowLockClause returns a SELECT suffix for PostgreSQL, optionally
// limiting a join's lock to the given table aliases. Locking the initial read
// prevents lost updates and missed resource changes. SQLite gets an empty
// suffix. Use lockRow first if a writer must wait instead of failing to
// upgrade a stale SQLite read snapshot.
func (s *service) optionalRowLockClause(mode rowLockMode, aliases ...string) string {
	if s.cfg.GetProvider() != config.DatabaseProviderPostgres {
		return ""
	}
	if len(aliases) > 0 {
		return string(mode) + " OF " + strings.Join(aliases, ", ")
	}
	return string(mode)
}

// lockRow locks and reads one row in tx. The caller supplies a unique predicate
// including any live-row filter. Scan returns sql.ErrNoRows for a missing row.
// To serialize writers on SQLite, call this before the transaction's first read.
// The table must have an updated_at column for the metadata-neutral write.
func (s *service) lockRow(
	ctx context.Context,
	tx *sql.Tx,
	table string,
	where sq.Eq,
	mode rowLockMode,
	columns ...string,
) sq.RowScanner {
	if s.cfg.GetProvider() == config.DatabaseProviderSqlite {
		return s.sq.Update(table).
			Set("updated_at", sq.Expr("updated_at")).
			Where(where).
			Suffix("RETURNING " + strings.Join(columns, ", ")).
			RunWith(tx).
			QueryRowContext(ctx)
	}

	return s.sq.Select(columns...).
		From(table).
		Where(where).
		Suffix(string(mode)).
		RunWith(tx).
		QueryRowContext(ctx)
}

// lockExistingRow takes the same lock as lockRow when only existence matters.
// It returns ErrNotFound if the predicate matches no row.
func (s *service) lockExistingRow(
	ctx context.Context,
	tx *sql.Tx,
	table string,
	where sq.Eq,
	mode rowLockMode,
) error {
	var one int
	err := s.lockRow(ctx, tx, table, where, mode, "1").Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
