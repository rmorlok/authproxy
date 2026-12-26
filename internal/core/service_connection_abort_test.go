package core

import (
	"context"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/rmorlok/authproxy/internal/auth_methods/oauth2"
	"github.com/rmorlok/authproxy/internal/database"
	mockDb "github.com/rmorlok/authproxy/internal/database/mock"
	"github.com/rmorlok/authproxy/internal/encrypt"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupAbortTest(t *testing.T, ctrl *gomock.Controller, sf *cschema.SetupFlow, setupStep *cschema.SetupStep) (*connection, *mockDb.MockDB) {
	conn, db := newTestConnectionWithSetupFlow(t, ctrl, sf)
	conn.SetupStep = setupStep

	// Set up the encrypt service on the main service so getConnection can decrypt the connector generation
	conn.s.encrypt = encrypt.NewFakeEncryptService(false)

	// Mock the DB calls that getConnection makes
	db.EXPECT().GetConnection(gomock.Any(), conn.Id).Return(&conn.Connection, nil).AnyTimes()
	db.EXPECT().GetConnectorGeneration(gomock.Any(), conn.connector.Id, conn.connector.Generation).Return(&database.ConnectorWithDefinition{
		Id:                  conn.connector.Id,
		Generation:          conn.connector.Generation,
		Labels:              conn.connector.GetLabels(),
		ConnectorState:      database.ConnectorStateActive,
		GenerationState:     database.ConnectorGenerationStatePrimary,
		EncryptedDefinition: conn.connector.EncryptedDefinition,
	}, nil).AnyTimes()

	return conn, db
}

func TestAbortConnection(t *testing.T) {
	t.Run("returns error when setup is complete", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		conn, _ := setupAbortTest(t, ctrl, &cschema.SetupFlow{}, nil)

		err := conn.s.AbortConnection(context.Background(), conn.Id)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already complete")
	})

	t.Run("aborts preconnect connection", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		step := cschema.MustNewSetupStep("tenant")
		conn, db := setupAbortTest(t, ctrl, &cschema.SetupFlow{
			Preconnect: &cschema.SetupFlowPhase{
				Steps: []cschema.SetupFlowStep{
					{Id: "tenant", JsonSchema: tenantSchema},
				},
			},
		}, &step)

		db.EXPECT().SetConnectionState(gomock.Any(), conn.Id, database.ConnectionStateDisconnected).Return(nil)
		db.EXPECT().DeleteConnection(gomock.Any(), conn.Id).Return(nil)

		err := conn.s.AbortConnection(context.Background(), conn.Id)
		require.NoError(t, err)
	})

	t.Run("aborts auth step connection", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		step := cschema.MustNewSetupStep(oauth2.OAuth2AuthorizeStepId)
		conn, db := setupAbortTest(t, ctrl, &cschema.SetupFlow{
			Preconnect: &cschema.SetupFlowPhase{
				Steps: []cschema.SetupFlowStep{
					{Id: "tenant", JsonSchema: tenantSchema},
				},
			},
		}, &step)

		db.EXPECT().SetConnectionState(gomock.Any(), conn.Id, database.ConnectionStateDisconnected).Return(nil)
		db.EXPECT().DeleteConnection(gomock.Any(), conn.Id).Return(nil)

		err := conn.s.AbortConnection(context.Background(), conn.Id)
		require.NoError(t, err)
	})

	t.Run("aborts configure step connection", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		step := cschema.MustNewSetupStep("workspace")
		conn, db := setupAbortTest(t, ctrl, &cschema.SetupFlow{
			Configure: &cschema.SetupFlowPhase{
				Steps: []cschema.SetupFlowStep{
					{Id: "workspace", JsonSchema: workspaceSchema},
				},
			},
		}, &step)

		db.EXPECT().SetConnectionState(gomock.Any(), conn.Id, database.ConnectionStateDisconnected).Return(nil)
		db.EXPECT().DeleteConnection(gomock.Any(), conn.Id).Return(nil)

		err := conn.s.AbortConnection(context.Background(), conn.Id)
		require.NoError(t, err)
	})
}
