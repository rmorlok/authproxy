package database

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTransaction checks that writes persist only when the callback and commit succeed.
func TestTransaction(t *testing.T) {
	_, db, rawDB := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)

	// Defer the foreign key check until commit so the insert itself can succeed.
	_, err := rawDB.Exec(`CREATE TABLE transaction_test (
		id INTEGER PRIMARY KEY,
		parent_id INTEGER REFERENCES transaction_test (id) DEFERRABLE INITIALLY DEFERRED
	)`)
	require.NoError(t, err)

	t.Run("commit error", func(t *testing.T) {
		err := s.transaction(func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO transaction_test (id, parent_id) VALUES (1, 99)`)
			require.NoError(t, err)
			return nil
		})

		// The constraint violation occurs at commit and must reach the caller.
		require.Error(t, err)
		require.Contains(t, strings.ToLower(err.Error()), "foreign key constraint")
	})

	t.Run("callback error", func(t *testing.T) {
		callbackErr := errors.New("callback failed")
		err := s.transaction(func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO transaction_test (id) VALUES (2)`)
			require.NoError(t, err)
			return callbackErr
		})

		// The callback error survives rollback.
		require.ErrorIs(t, err, callbackErr)
	})

	t.Run("callback panic", func(t *testing.T) {
		// A panic propagates to the caller after cleanup.
		require.PanicsWithValue(t, "callback panicked", func() {
			_ = s.transaction(func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO transaction_test (id) VALUES (3)`)
				require.NoError(t, err)
				panic("callback panicked")
			})
		})
	})

	t.Run("success", func(t *testing.T) {
		err := s.transaction(func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO transaction_test (id) VALUES (4)`)
			return err
		})
		require.NoError(t, err)

		// Only the successful transaction's write is visible outside the transaction.
		var count, id int
		require.NoError(t, rawDB.QueryRow(`SELECT COUNT(*), MAX(id) FROM transaction_test`).Scan(&count, &id))
		require.Equal(t, 1, count)
		require.Equal(t, 4, id)
	})
}
