package database

import (
	"context"
	"fmt"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/sqlh"
	"github.com/stretchr/testify/require"
)

// TestConnectorStateMigration checks the lifecycle of existing connectors and
// verifies that rolling back the new column preserves their visibility.
func TestConnectorStateMigration(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)

	// Start with a live connector and one deleted before lifecycle tracking.
	migrateDatabaseToVersion(t, s, 35)
	_, err := raw.Exec(`
		INSERT INTO connectors (id, namespace, name, created_at, updated_at, deleted_at) VALUES
			('cxr_live', 'root', 'live', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cxr_gone', 'root', 'gone', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
	`)
	require.NoError(t, err)

	// Backfill from the deletion timestamp. Release states do not belong here.
	migrateDatabaseToVersion(t, s, 36)
	require.Equal(t, 2, sqlh.MustCount(raw, `SELECT count(*) FROM connectors
		WHERE (id = 'cxr_live' AND state = 'active' AND deleted_at IS NULL)
		   OR (id = 'cxr_gone' AND state = 'destroyed' AND deleted_at IS NOT NULL)`))
	_, err = raw.Exec("UPDATE connectors SET state = 'primary' WHERE id = 'cxr_live'")
	require.Error(t, err)

	// The original rows and their deletion timestamps survive the downgrade.
	migrateDatabaseToVersion(t, s, 35)
	var state string
	require.ErrorContains(t, raw.QueryRow("SELECT state FROM connectors").Scan(&state), "state")
	require.Equal(t, 2, sqlh.MustCount(raw, `SELECT count(*) FROM connectors
		WHERE (id = 'cxr_live' AND deleted_at IS NULL)
		   OR (id = 'cxr_gone' AND deleted_at IS NOT NULL)`))
}

// TestConnectorStateFilters exercises independent lifecycle and release filters
// on both the ranked connector list and the generation list across pages.
func TestConnectorStateFilters(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	ctx := context.Background()

	// Each connector has an archived generation and a newer active generation.
	// The middle connector stays active so a lost filter changes the second page.
	first := apid.MustParse("cxr_testgmail0000001")
	middle := apid.MustParse("cxr_testgmail0000002")
	last := apid.MustParse("cxr_testgmail0000003")
	for _, id := range []apid.ID{first, middle, last} {
		require.NoError(t, db.UpsertConnectorGeneration(ctx, testConnectorWithDefinition(id, "root", "", 1)))
		require.NoError(t, db.SetConnectorGenerationState(ctx, id, 1, ConnectorGenerationStateArchived))
		next := testConnectorWithDefinition(id, "root", "", 2)
		require.NoError(t, db.UpsertConnectorGeneration(ctx, next))
		require.Equal(t, ConnectorStateActive, next.ConnectorState)
		require.NoError(t, db.SetConnectorGenerationState(ctx, id, 2, ConnectorGenerationStateActive))
	}
	_, err := raw.Exec(fmt.Sprintf("UPDATE connectors SET state = 'destroying' WHERE id <> '%s'", middle))
	require.NoError(t, err)

	// An exact lookup projects the parent lifecycle along with the old release.
	pinned, err := db.GetConnectorGeneration(ctx, first, 1)
	require.NoError(t, err)
	require.Equal(t, ConnectorStateDestroying, pinned.ConnectorState)
	require.Equal(t, ConnectorGenerationStateArchived, pinned.GenerationState)

	// The ranked list selects the active release before filtering it.
	page := db.ListConnectorsBuilder().ForConnectorState(ConnectorStateDestroying).
		ForState(ConnectorGenerationStateActive).Limit(1).FetchPage(ctx)
	require.NoError(t, page.Error)
	require.Len(t, page.Results, 1)
	require.Equal(t, first, page.Results[0].Id)
	require.Equal(t, ConnectorStateDestroying, page.Results[0].ConnectorState)
	require.Equal(t, ConnectorGenerationStateActive, page.Results[0].GenerationState)
	connectors, err := db.ListConnectorsFromCursor(ctx, page.Cursor)
	require.NoError(t, err)
	page = connectors.FetchPage(ctx)
	require.NoError(t, page.Error)
	require.Len(t, page.Results, 1)
	require.Equal(t, last, page.Results[0].Id)
	require.False(t, page.HasMore)

	// The generation list can still target archived definitions on those same connectors.
	page = db.ListConnectorGenerationsBuilder().ForConnectorState(ConnectorStateDestroying).
		ForState(ConnectorGenerationStateArchived).Limit(1).FetchPage(ctx)
	require.NoError(t, page.Error)
	require.Len(t, page.Results, 1)
	require.Equal(t, first, page.Results[0].Id)
	generations, err := db.ListConnectorGenerationsFromCursor(ctx, page.Cursor)
	require.NoError(t, err)
	page = generations.FetchPage(ctx)
	require.NoError(t, page.Error)
	require.Len(t, page.Results, 1)
	require.Equal(t, last, page.Results[0].Id)
	require.Equal(t, ConnectorStateDestroying, page.Results[0].ConnectorState)
	require.Equal(t, ConnectorGenerationStateArchived, page.Results[0].GenerationState)
	require.False(t, page.HasMore)
}
