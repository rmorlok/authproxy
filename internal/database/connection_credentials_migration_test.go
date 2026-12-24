package database

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestConnectionCredentialsMigrationRepairsLegacyRows exercises the upgrade
// from a database that allowed active credentials to outlive their connections.
func TestConnectionCredentialsMigrationRepairsLegacyRows(t *testing.T) {
	_, db, rawDB := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)
	migrateDatabaseToVersion(t, s, 30)

	// Seed the rows an older deployment could leave after rotation, soft
	// deletion, and purging. Write fixtures directly to bypass today's checks.
	_, err := rawDB.Exec(`
		INSERT INTO connections (id, namespace, name, deleted_at) VALUES
			('cxn_deleted', 'root', 'deleted', '2024-03-15T10:00:00Z'),
			('cxn_live', 'root', 'live', NULL)
	`)
	require.NoError(t, err)
	_, err = rawDB.Exec(`
		INSERT INTO connection_credentials (id, connection_id, encrypted_credentials, deleted_at) VALUES
			('deleted_active', 'cxn_deleted', '{"id":"dek_test","d":"credential"}', NULL),
			('deleted_retired', 'cxn_deleted', '{"id":"dek_test","d":"credential"}', '2024-03-01T10:00:00Z'),
			('orphan_active', 'cxn_purged', '{"id":"dek_test","d":"credential"}', NULL),
			('orphan_retired', 'cxn_purged', '{"id":"dek_test","d":"credential"}', '2024-03-01T10:00:00Z'),
			('live_active', 'cxn_live', '{"id":"dek_test","d":"credential"}', NULL)
	`)
	require.NoError(t, err)

	migrateDatabaseToVersion(t, s, 31)

	// Only rows with an existing parent survive. The newly retired row takes
	// its parent's deletion time, the rotated row keeps its own, and the live
	// connection's credential remains active.
	rows, err := rawDB.Query("SELECT id, deleted_at FROM connection_credentials")
	require.NoError(t, err)
	defer rows.Close()
	deletedAtByID := make(map[string]sql.NullTime)
	for rows.Next() {
		var id string
		var deletedAt sql.NullTime
		require.NoError(t, rows.Scan(&id, &deletedAt))
		if deletedAt.Valid {
			deletedAt.Time = deletedAt.Time.UTC()
		}
		deletedAtByID[id] = deletedAt
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[string]sql.NullTime{
		"deleted_active":  {Time: time.Date(2024, time.March, 15, 10, 0, 0, 0, time.UTC), Valid: true},
		"deleted_retired": {Time: time.Date(2024, time.March, 1, 10, 0, 0, 0, time.UTC), Valid: true},
		"live_active":     {},
	}, deletedAtByID)
}
