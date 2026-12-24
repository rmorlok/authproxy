package database

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestOAuth2TokenMigrationRepairsLegacyRows exercises the upgrade from a
// database where issued tokens could outlive their connection.
func TestOAuth2TokenMigrationRepairsLegacyRows(t *testing.T) {
	_, db, rawDB := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)
	migrateDatabaseToVersion(t, s, 31)

	// Seed legacy data for live, deleted, and already purged connections.
	// Direct writes reproduce rows left behind by earlier connection deletions.
	_, err := rawDB.Exec(`
		INSERT INTO connections (id, namespace, name, deleted_at) VALUES
			('cxn_deleted', 'root', 'deleted', '2024-03-15T10:00:00Z'),
			('cxn_live', 'root', 'live', NULL)
	`)
	require.NoError(t, err)
	_, err = rawDB.Exec(`
		INSERT INTO oauth2_tokens (id, connection_id, refreshed_from_id, deleted_at) VALUES
			('deleted_retired', 'cxn_deleted', NULL, '2024-03-01T10:00:00Z'),
			('deleted_active', 'cxn_deleted', 'deleted_retired', NULL),
			('orphan_retired', 'cxn_purged', NULL, '2024-03-01T10:00:00Z'),
			('orphan_active', 'cxn_purged', 'orphan_retired', NULL),
			('live_active', 'cxn_live', NULL, NULL)
	`)
	require.NoError(t, err)

	migrateDatabaseToVersion(t, s, 32)

	// The orphan rows are gone, the live connection's token remains active,
	// and each retired token has the timestamp that governs its retention.
	rows, err := rawDB.Query("SELECT id, deleted_at FROM oauth2_tokens")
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
