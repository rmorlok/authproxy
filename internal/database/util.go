package database

import (
	"database/sql"
	"errors"
)

// transaction runs fn in a transaction and commits when fn returns nil. It
// returns errors from beginning the transaction, running fn, or committing.
// Deferred rollback cleans up if fn fails or panics.
func (s *service) transaction(fn func(tx *sql.Tx) error) error {
	tx, err := s.db.Begin()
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
