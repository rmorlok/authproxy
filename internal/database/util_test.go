package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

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
		err := s.transaction(t.Context(), func(tx *sql.Tx) error {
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
		err := s.transaction(t.Context(), func(tx *sql.Tx) error {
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
			_ = s.transaction(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.Exec(`INSERT INTO transaction_test (id) VALUES (3)`)
				require.NoError(t, err)
				panic("callback panicked")
			})
		})
	})

	t.Run("success", func(t *testing.T) {
		err := s.transaction(t.Context(), func(tx *sql.Tx) error {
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

// TestTransactionHonorsContextWhileWaitingForConnection checks that beginning a
// transaction stops waiting for a pool connection once the caller's context
// deadline passes, instead of blocking until a connection is freed.
func TestTransactionHonorsContextWhileWaitingForConnection(t *testing.T) {
	_, db, rawDB := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)

	// Limit the pool to one connection and hold it so BeginTx must wait.
	rawDB.SetMaxOpenConns(1)
	held, err := rawDB.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })

	// Begin a transaction with a short deadline while the only connection is held.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	called := false
	start := time.Now()
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		called = true
		return nil
	})
	elapsed := time.Since(start)

	// The deadline error reaches the caller promptly and fn never runs.
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, called)
	require.Less(t, elapsed, time.Second)

	// Once the connection is released, a transaction can begin again.
	require.NoError(t, held.Close())
	require.NoError(t, s.transaction(t.Context(), func(tx *sql.Tx) error { return nil }))
}
