package database

import (
	"testing"

	"github.com/rmorlok/authproxy/internal/sqlh"
	"github.com/stretchr/testify/require"
)

// TestConnectorDestroyingMigration verifies that installing and removing the
// guard preserves both live and previously soft-deleted logical connectors.
func TestConnectorDestroyingMigration(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)

	// Seed both cases using the schema before the guard existed.
	migrateDatabaseToVersion(t, s, 33)
	_, err := raw.Exec(`
		INSERT INTO connectors (id, namespace, name, created_at, updated_at, deleted_at) VALUES
			('cxr_live', 'root', 'live', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cxr_gone', 'root', 'gone', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
	`)
	require.NoError(t, err)

	// Upgrading must neither initiate destruction nor resurrect a tombstone.
	migrateDatabaseToVersion(t, s, 34)
	require.Equal(t, 2, sqlh.MustCount(raw, "SELECT count(*) FROM connectors WHERE destroying = FALSE"))
	const preserved = `SELECT count(*) FROM connectors
		WHERE (id = 'cxr_live' AND deleted_at IS NULL)
		   OR (id = 'cxr_gone' AND deleted_at IS NOT NULL)`
	require.Equal(t, 2, sqlh.MustCount(raw, preserved))

	// Rolling back removes just the flag and leaves the data accessible.
	migrateDatabaseToVersion(t, s, 33)
	var destroying bool
	require.ErrorContains(t, raw.QueryRow("SELECT destroying FROM connectors").Scan(&destroying), "destroying")
	require.Equal(t, 2, sqlh.MustCount(raw, preserved))
}
