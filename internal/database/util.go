package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
//
// If ctx is done and database/sql has already rolled the transaction back, fn
// or Commit can fail with sql.ErrTxDone rather than the context error. Those
// errors are returned with ctx.Err() added to the chain so callers (such as
// the HTTP error mapping that turns context.Canceled into a 499) still see the
// cancellation.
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
		err = withContextCause(ctx, err)
		s.logger.Error("error in transaction; rolling back", "error", err)
		return err
	}

	return withContextCause(ctx, tx.Commit())
}

// withContextCause adds ctx.Err() to err's chain when err reports that the
// transaction was already finished (sql.ErrTxDone) and ctx is done, which means
// database/sql rolled the transaction back because of the cancellation or
// deadline. Other errors, including nil, are returned unchanged.
func withContextCause(ctx context.Context, err error) error {
	if err == nil || !errors.Is(err, sql.ErrTxDone) {
		return err
	}
	ctxErr := ctx.Err()
	if ctxErr == nil || errors.Is(err, ctxErr) {
		return err
	}
	// Wrap both so errors.Is matches the context error and sql.ErrTxDone.
	return fmt.Errorf("%w: %w", ctxErr, err)
}
