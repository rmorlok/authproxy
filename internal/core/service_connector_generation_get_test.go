package core

import (
	"context"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/mock"
	"github.com/rmorlok/authproxy/internal/database"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	"github.com/stretchr/testify/require"
)

// TestGetConnectorGeneration checks that a pinned read preserves both the
// connector lifecycle and the observed release even after demotion.
func TestGetConnectorGeneration(t *testing.T) {
	ctrl := gomock.NewController(t)
	s, db, _, _, _, e := FullMockService(t, ctrl)

	// The generation was published as primary, then demoted during cleanup.
	id := apid.New(apid.PrefixConnector)
	generation := uint64(1)
	resource := connectorResourceForMock(id, generation, database.ConnectorGenerationStatePrimary, map[string]string{"type": "test"}, cschema.ConnectorDefinition{
		DisplayName: "Test Connector",
		Auth:        cschema.NewNoAuth(),
	})
	resource.Status = &cschema.ConnectorStatus{
		State:   cschema.ConnectorStateDestroying,
		Release: cschema.ConnectorReleaseStatus{State: cschema.ConnectorReleaseStateActive},
	}
	mock.MockConnectorRetrival(context.Background(), db, e, resource)

	// Hydration keeps the definition available alongside both observed states.
	c, err := s.GetConnectorGeneration(context.Background(), id, generation)
	require.NoError(t, err)
	require.Equal(t, "test", c.GetLabels()["type"])
	require.Equal(t, database.ConnectorStateDestroying, c.GetConnectorState())
	require.Equal(t, database.ConnectorGenerationStateActive, c.GetGenerationState())
	require.Equal(t, resource.Status, c.GetResource().Status)
}
