package mock

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/golang/mock/gomock"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	mockDb "github.com/rmorlok/authproxy/internal/database/mock"
	"github.com/rmorlok/authproxy/internal/encfield"
	mockE "github.com/rmorlok/authproxy/internal/encrypt/mock"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
)

// MockConnectionRetrieval sets up the service to retrieve a connection with an associated connector any number of times
func MockConnectionRetrieval(ctx context.Context, dbMock *mockDb.MockDB, e *mockE.MockE, connUuuid apid.ID, definition *cschema.ConnectorDefinition) {
	clock := apctx.GetClock(ctx)
	connectorID := apid.New(apid.PrefixConnector)
	generation := uint64(1)

	dbMock.
		EXPECT().
		GetConnection(gomock.Any(), connUuuid).
		Return(&database.Connection{
			Id:                  connUuuid,
			State:               database.ConnectionStateConfigured,
			ConnectorId:         connectorID,
			ConnectorGeneration: generation,
			CreatedAt:           clock.Now(),
			UpdatedAt:           clock.Now(),
		}, nil).
		AnyTimes()

	mockConnectorDefinitionRetrieval(ctx, dbMock, e, database.ConnectorWithDefinition{
		Id:              connectorID,
		Generation:      generation,
		ConnectorState:  database.ConnectorStateActive,
		GenerationState: database.ConnectorGenerationStatePrimary,
	}, definition)
}

// MockConnectorRetrival sets up mocks to retrieve a connector from the service any number of times.
func MockConnectorRetrival(ctx context.Context, dbMock *mockDb.MockDB, e *mockE.MockE, c *cschema.Connector) {
	row := database.ConnectorWithDefinition{
		Id:              c.GetId(),
		Generation:      c.Metadata.Generation,
		GenerationState: database.ConnectorGenerationStatePrimary,
		Labels:          c.Metadata.Labels,
		Annotations:     c.Metadata.Annotations,
	}
	if c.Spec.Release.DesiredState != "" {
		row.GenerationState = database.ConnectorGenerationState(c.Spec.Release.DesiredState)
	}
	// An observed generation may have been retired since publication.
	if c.Status != nil && c.Status.Release.State != "" {
		row.GenerationState = database.ConnectorGenerationState(c.Status.Release.State)
	}
	// A fixture without explicit status describes a single generation. Supply
	// status.state when other generations also determine availability.
	if c.Status != nil && c.Status.State != "" {
		row.ConnectorState = database.ConnectorState(c.Status.State)
	} else {
		row.ConnectorState = singleGenerationConnectorState(row.GenerationState)
	}
	mockConnectorDefinitionRetrieval(ctx, dbMock, e, row, &c.Spec.Definition)
}

// mockConnectorDefinitionRetrieval makes a joined connector and generation
// available for retrieval and subsequent decryption.
func mockConnectorDefinitionRetrieval(
	ctx context.Context, dbMock *mockDb.MockDB, e *mockE.MockE,
	row database.ConnectorWithDefinition, definition *cschema.ConnectorDefinition,
) {
	clock := apctx.GetClock(ctx)
	row.CreatedAt = clock.Now()
	row.UpdatedAt = row.CreatedAt
	row.EncryptedDefinition = encfield.EncryptedField{
		ID:   "dek_mock",
		Data: fmt.Sprintf("%s-encrypted-definition", row.Id.String()),
	}

	dbMock.
		EXPECT().
		GetConnectorGeneration(gomock.Any(), row.Id, row.Generation).
		Return(&row, nil).
		AnyTimes()

	connJson, err := json.Marshal(definition)
	if err != nil {
		panic(err)
	}

	e.
		EXPECT().
		DecryptString(
			gomock.Any(),
			row.EncryptedDefinition).
		Return(string(connJson), nil).
		AnyTimes()
}
