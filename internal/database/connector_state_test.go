package database

import (
	"context"
	"fmt"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/sqlh"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	"github.com/stretchr/testify/require"
)

// TestConnectorStateMigration checks the lifecycle of existing connectors and
// verifies that rolling back the new column preserves their visibility.
func TestConnectorStateMigration(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)

	// Include a deleted parent whose old primary must not revive it, and a
	// deleted primary whose parent now has just one draft and one old release.
	migrateDatabaseToVersion(t, s, 35)
	_, err := raw.Exec(`
		INSERT INTO connectors (id, namespace, name, created_at, updated_at, deleted_at) VALUES
			('cxr_live', 'root', 'live', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cxr_draft', 'root', 'draft', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cxr_retired', 'root', 'retired', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cxr_gone', 'root', 'gone', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
		INSERT INTO connector_generations
			(id, connector_id, generation, state, encrypted_definition, created_at, updated_at, deleted_at)
		VALUES
			('cgn_1', 'cxr_live', 1, 'primary', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cgn_2', 'cxr_live', 2, 'draft', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cgn_3', 'cxr_draft', 1, 'primary', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
			('cgn_4', 'cxr_draft', 2, 'active', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cgn_5', 'cxr_draft', 3, 'draft', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cgn_6', 'cxr_retired', 1, 'active', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cgn_7', 'cxr_retired', 2, 'archived', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL),
			('cgn_8', 'cxr_gone', 1, 'primary', '{}', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL)
	`)
	require.NoError(t, err)

	// Backfill in priority order and reject generation-only states on the parent.
	migrateDatabaseToVersion(t, s, 36)
	require.Equal(t, 4, sqlh.MustCount(raw, `SELECT count(*) FROM connectors
		WHERE (id = 'cxr_live' AND state = 'active' AND deleted_at IS NULL)
		   OR (id = 'cxr_draft' AND state = 'draft' AND deleted_at IS NULL)
		   OR (id = 'cxr_retired' AND state = 'archived' AND deleted_at IS NULL)
		   OR (id = 'cxr_gone' AND state = 'destroyed' AND deleted_at IS NOT NULL)`))
	_, err = raw.Exec("UPDATE connectors SET state = 'primary' WHERE id = 'cxr_live'")
	require.Error(t, err)

	// The original rows and their deletion timestamps survive the downgrade.
	migrateDatabaseToVersion(t, s, 35)
	var state string
	require.ErrorContains(t, raw.QueryRow("SELECT state FROM connectors").Scan(&state), "state")
	require.Equal(t, 4, sqlh.MustCount(raw, `SELECT count(*) FROM connectors
		WHERE (id IN ('cxr_live', 'cxr_draft', 'cxr_retired') AND deleted_at IS NULL)
		   OR (id = 'cxr_gone' AND deleted_at IS NOT NULL)`))
}

// TestConnectorStateFilters exercises independent lifecycle and release filters
// on both the ranked connector list and the generation list across pages.
func TestConnectorStateFilters(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	ctx := context.Background()

	// Only the middle connector has a primary. Its older active generation
	// also makes it easy to spot a lost release filter on the second page.
	first := apid.MustParse("cxr_testgmail0000001")
	middle := apid.MustParse("cxr_testgmail0000002")
	last := apid.MustParse("cxr_testgmail0000003")
	for _, id := range []apid.ID{first, middle, last} {
		require.NoError(t, db.UpsertConnectorGeneration(ctx, testConnectorWithDefinition(id, "root", "", 1)))
		require.NoError(t, db.SetConnectorGenerationState(ctx, id, 1, ConnectorGenerationStatePrimary))
		next := testConnectorWithDefinition(id, "root", "", 2)
		next.GenerationState = ConnectorGenerationStatePrimary
		require.NoError(t, db.UpsertConnectorGeneration(ctx, next))
		if id != middle {
			require.NoError(t, db.SetConnectorGenerationState(ctx, id, 1, ConnectorGenerationStateArchived))
			require.NoError(t, db.SetConnectorGenerationState(ctx, id, 2, ConnectorGenerationStateActive))
		}
	}

	// Simulate cleanup in progress on both sides of the primary connector.
	_, err := raw.Exec(fmt.Sprintf("UPDATE connectors SET state = 'destroying' WHERE id <> '%s'", middle))
	require.NoError(t, err)

	// An exact lookup projects the parent lifecycle along with the old release.
	pinned, err := db.GetConnectorGeneration(ctx, first, 1)
	require.NoError(t, err)
	require.Equal(t, ConnectorStateDestroying, pinned.ConnectorState)
	require.Equal(t, ConnectorGenerationStateArchived, pinned.GenerationState)

	// Lifecycle ordering puts the active connector before the destroying
	// ones, even though its primary generation would sort after active.
	ordered := db.ListConnectorsBuilder().OrderBy(ConnectorOrderByState, pagination.OrderByAsc).FetchPage(ctx)
	require.NoError(t, ordered.Error)
	require.Len(t, ordered.Results, 3)
	require.Equal(t, middle, ordered.Results[0].Id)
	require.Equal(t, ConnectorStateActive, ordered.Results[0].ConnectorState)
	require.Equal(t, ConnectorGenerationStatePrimary, ordered.Results[0].GenerationState)

	// The connector filter follows the parent state through continuation.
	page := db.ListConnectorsBuilder().ForState(ConnectorStateDestroying).Limit(1).FetchPage(ctx)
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

	// The generation list filters archived definitions regardless of lifecycle.
	page = db.ListConnectorGenerationsBuilder().ForState(ConnectorGenerationStateArchived).Limit(1).FetchPage(ctx)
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

	// After the middle connector loses its primary, its live draft should
	// determine both the parent state and the definition shown in the list.
	_, err = raw.Exec("UPDATE connector_generations SET deleted_at = CURRENT_TIMESTAMP WHERE state = 'primary'")
	require.NoError(t, err)
	require.NoError(t, db.SetConnectorGenerationState(ctx, middle, 1, ConnectorGenerationStateDraft))
	page = db.ListConnectorsBuilder().ForState(ConnectorStateDraft).FetchPage(ctx)
	require.NoError(t, page.Error)
	require.Len(t, page.Results, 1)
	require.Equal(t, middle, page.Results[0].Id)
	require.Equal(t, ConnectorGenerationStateDraft, page.Results[0].GenerationState)
}
