package database

import (
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	"github.com/stretchr/testify/require"
	clock "k8s.io/utils/clock/testing"
)

// TestUpdateConnectionForGenerationMigration checks that an admitted migration
// returns the metadata and timestamps persisted under the new generation.
func TestUpdateConnectionForGenerationMigration(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	now := time.Date(2026, time.July, 3, 12, 0, 0, 123456789, time.UTC)
	ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

	// Each generation supplies a different label for the connection to inherit.
	require.NoError(t, db.CreateNamespace(ctx, &Namespace{
		Path:   "root.tenant",
		State:  NamespaceStateActive,
		Labels: Labels{"tier": "pro"},
	}))

	connectorID := apid.New(apid.PrefixConnector)
	require.NoError(t, db.UpsertConnectorGeneration(ctx, &ConnectorWithDefinition{
		Id:                  connectorID,
		Generation:          1,
		Namespace:           "root.tenant",
		State:               ConnectorGenerationStateDraft,
		Labels:              Labels{"type": "v1"},
		EncryptedDefinition: encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "d1"},
	}))
	require.NoError(t, db.UpsertConnectorGeneration(ctx, &ConnectorWithDefinition{
		Id:                  connectorID,
		Generation:          2,
		Namespace:           "root.tenant",
		State:               ConnectorGenerationStatePrimary,
		Labels:              Labels{"type": "v2"},
		EncryptedDefinition: encfield.EncryptedField{ID: apid.MustParse("dek_test000000000002"), Data: "d2"},
	}))

	// Keep the original connection pinned to the first generation.
	connID := apid.New(apid.PrefixConnection)
	require.NoError(t, db.CreateConnection(ctx, &Connection{
		Id:                  connID,
		Namespace:           "root.tenant",
		ConnectorId:         connectorID,
		ConnectorGeneration: 1,
		State:               ConnectionStateConfigured,
		Labels:              Labels{"subscription": "gold"},
		Annotations:         Annotations{"note": "old"},
	}))

	// Replace the configuration and setup state during migration.
	step := cschema.MustNewSetupStep("configure-team")
	health := ConnectionHealthStateUnhealthy
	updated, err := db.UpdateConnectionForGenerationMigration(ctx, ConnectionGenerationMigrationUpdate{
		Id:                     connID,
		ConnectorId:            connectorID,
		ConnectorGeneration:    2,
		EncryptedConfiguration: &encfield.EncryptedField{ID: apid.MustParse("dek_test000000000003"), Data: "cfg"},
		UserLabels:             map[string]string{"subscription": "platinum"},
		Annotations:            map[string]string{"note": "new"},
		SetupStep:              &step,
		HealthState:            &health,
	})
	require.NoError(t, err)

	// The returned replacement must match a later database read.
	stored, err := db.GetConnection(ctx, connID)
	require.NoError(t, err)
	require.True(t, stored.UpdatedAt.Equal(updated.UpdatedAt))
	require.True(t, stored.EncryptedAt.Equal(*updated.EncryptedAt))
	require.Equal(t, uint64(2), updated.ConnectorGeneration)
	require.Equal(t, "platinum", updated.Labels["subscription"])
	require.Equal(t, "v2", updated.Labels["apxy/cxr/type"])
	require.Equal(t, "pro", updated.Labels["apxy/ns/tier"])
	require.Equal(t, "new", updated.Annotations["note"])
	require.Equal(t, ConnectionHealthStateUnhealthy, updated.HealthState)
	require.NotNil(t, updated.SetupStep)
	require.Equal(t, "configure-team", updated.SetupStep.String())
}
