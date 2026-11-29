package database

import (
	"context"
	"database/sql"
	"errors"
)

// transaction runs fn in a transaction and commits when fn returns nil. It
// returns errors from beginning the transaction, running fn, or committing.
// Deferred rollback cleans up if fn fails or panics.
//
// ctx bounds the whole transaction: beginning it honors cancellation and
// deadlines (including while waiting for a pool connection), and database/sql
// rolls the transaction back if ctx is done before Commit. Statements inside
// fn should use the *Context variants with the same ctx so they are bounded
// too.
func (s *service) transaction(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	defer func() {
		// Rollback reports ErrTxDone after the transaction has been finalized.
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			s.logger.Error("error rolling back transaction", "error", err)
		}
	}()

	if err := fn(tx); err != nil {
		s.logger.Error("error in transaction; rolling back", "error", err)
		return err
	}

	return tx.Commit()
}
