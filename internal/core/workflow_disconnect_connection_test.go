package core

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/registry"
	"github.com/cschleiden/go-workflows/tester"
	"github.com/golang/mock/gomock"
	"github.com/rmorlok/authproxy/internal/apasynq"
	mockAsynq "github.com/rmorlok/authproxy/internal/apasynq/mock"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	mockLog "github.com/rmorlok/authproxy/internal/aplog/mock"
	"github.com/rmorlok/authproxy/internal/auth_methods"
	mockAuthMethods "github.com/rmorlok/authproxy/internal/auth_methods/mock"
	mockOauth2 "github.com/rmorlok/authproxy/internal/auth_methods/oauth2/mock"
	"github.com/rmorlok/authproxy/internal/core/mock"
	"github.com/rmorlok/authproxy/internal/database"
	mockDb "github.com/rmorlok/authproxy/internal/database/mock"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/encrypt"
	mockEncrypt "github.com/rmorlok/authproxy/internal/encrypt/mock"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	tclock "k8s.io/utils/clock/testing"
)

func TestWorkflowDisconnectConnection(t *testing.T) {
	ctx := context.Background()
	connectionId := apid.New(apid.PrefixConnection)
	apiKeyConnector := &cschema.ConnectorDefinition{
		DisplayName: "Test Connector",
		Auth:        &cschema.Auth{InnerVal: &cschema.AuthApiKey{Type: cschema.AuthTypeAPIKey}},
	}

	setupWithMocks := func(t *testing.T) (*service, *mockDb.MockDB, *mockEncrypt.MockE, *gomock.Controller) {
		ctrl := gomock.NewController(t)
		db := mockDb.NewMockDB(ctrl)
		encrypt := mockEncrypt.NewMockE(ctrl)
		logger, _ := mockLog.NewTestLogger(t)

		svc := &service{
			cfg:                 nil,
			db:                  db,
			encrypt:             encrypt,
			ac:                  mockAsynq.NewMockClient(ctrl),
			logger:              logger,
			authMethodFactories: map[cschema.AuthType]auth_methods.Factory{},
		}
		return svc, db, encrypt, ctrl
	}

	t.Run("successfully disconnect connection", func(t *testing.T) {
		svc, dbMock, e, ctrl := setupWithMocks(t)
		defer ctrl.Finish()

		mock.MockConnectionRetrieval(context.Background(), dbMock, e, connectionId, apiKeyConnector)

		dbMock.
			EXPECT().
			SetConnectionState(gomock.Any(), connectionId, database.ConnectionStateDisconnected).
			Return(nil)

		dbMock.
			EXPECT().
			DeleteConnection(gomock.Any(), connectionId).
			Return(nil)

		err := svc.finalizeDisconnectConnectionV1(ctx, connectionId)

		assert.NoError(t, err)
	})

	t.Run("is retriable on database state update error", func(t *testing.T) {
		svc, dbMock, e, ctrl := setupWithMocks(t)
		defer ctrl.Finish()

		mock.MockConnectionRetrieval(context.Background(), dbMock, e, connectionId, apiKeyConnector)

		dbMock.
			EXPECT().
			SetConnectionState(gomock.Any(), connectionId, database.ConnectionStateDisconnected).
			Return(errors.New("some error"))

		err := svc.finalizeDisconnectConnectionV1(ctx, connectionId)
		assert.Error(t, err)
		assert.True(t, apasynq.IsRetriable(err))
	})

	t.Run("is retriable on database delete error", func(t *testing.T) {
		svc, dbMock, e, ctrl := setupWithMocks(t)
		defer ctrl.Finish()

		mock.MockConnectionRetrieval(context.Background(), dbMock, e, connectionId, apiKeyConnector)

		dbMock.
			EXPECT().
			SetConnectionState(gomock.Any(), connectionId, database.ConnectionStateDisconnected).
			Return(nil)

		dbMock.
			EXPECT().
			DeleteConnection(gomock.Any(), connectionId).
			Return(errors.New("some error"))

		err := svc.finalizeDisconnectConnectionV1(ctx, connectionId)
		assert.Error(t, err)
		assert.True(t, apasynq.IsRetriable(err))
	})
}

// disconnectRetryClock advances through each backoff as soon as the retry
// schedules it, so provider errors can exhaust the real retry loop immediately.
type disconnectRetryClock struct {
	*tclock.FakeClock
}

// After advances to the requested deadline and returns its ready channel.
func (c disconnectRetryClock) After(delay time.Duration) <-chan time.Time {
	timer := c.FakeClock.After(delay)
	c.Step(delay)
	return timer
}

// TestDisconnectConnectionWorkflowV1RetiresOAuth2Tokens runs the disconnect
// workflow with stored OAuth2 tokens and an unavailable provider revoke path.
func TestDisconnectConnectionWorkflowV1RetiresOAuth2Tokens(t *testing.T) {
	for _, tc := range []struct {
		name           string
		supportsRevoke bool
	}{
		{name: "provider rejects revocation", supportsRevoke: true},
		{name: "connector has no revocation endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, db := database.MustApplyBlankTestDbConfig(t, nil)
			ctx := t.Context()
			logger, _ := mockLog.NewTestLogger(t)
			e := encrypt.NewFakeEncryptService(false)

			// Seed a live connection and a token that only local deletion can
			// retire when provider revocation fails or is skipped.
			oauth := &cschema.AuthOAuth2{Type: cschema.AuthTypeOAuth2}
			if tc.supportsRevoke {
				oauth.Revocation = &cschema.AuthOauth2Revocation{Endpoint: "https://example.com/revoke"}
			}
			definition := cschema.ConnectorDefinition{
				DisplayName: "OAuth Connector",
				Auth:        &cschema.Auth{InnerVal: oauth},
			}
			connector := migrationTestDBConnectorGeneration(t, e, apid.New(apid.PrefixConnector), 1,
				database.ConnectorGenerationStatePrimary, definition)
			require.NoError(t, db.UpsertConnectorGeneration(ctx, connector))
			conn := &database.Connection{
				Id:                  apid.New(apid.PrefixConnection),
				Namespace:           connector.Namespace,
				ConnectorId:         connector.Id,
				ConnectorGeneration: connector.Generation,
				State:               database.ConnectionStateDisconnecting,
			}
			require.NoError(t, db.CreateConnection(ctx, conn))
			encryptedToken := encfield.EncryptedField{ID: "dek_test", Data: "token"}
			token, err := db.InsertOAuth2Token(ctx, conn.Id, nil, encryptedToken, encryptedToken, nil,
				database.OAuth2RefreshTokenExpiry{}, "", "", nil)
			require.NoError(t, err)

			ctrl := gomock.NewController(t)
			factory := mockOauth2.NewMockFactory(ctrl)
			auth := mockAuthMethods.NewMockAuthenticator(ctrl)
			factory.EXPECT().NewAuthenticator(gomock.Any()).Return(auth)
			auth.EXPECT().SupportsRevoke().Return(tc.supportsRevoke)
			if tc.supportsRevoke {
				// Each provider attempt must see the token while the
				// connection is still live, including the final retry.
				auth.EXPECT().Revoke(gomock.Any()).DoAndReturn(func(ctx context.Context) error {
					stored, err := db.GetOAuth2Token(ctx, conn.Id)
					if assert.NoError(t, err) {
						assert.Equal(t, token.Id, stored.Id)
					}
					_, err = db.GetConnection(ctx, conn.Id)
					assert.NoError(t, err)
					return errors.New("provider denied token revocation")
				}).Times(maxRevokeAttempts)
			}
			svc := &service{
				db:      db,
				encrypt: e,
				logger:  logger,
				authMethodFactories: map[cschema.AuthType]auth_methods.Factory{
					cschema.AuthTypeOAuth2: factory,
				},
			}

			// Execute the real activities so finalization reaches the
			// shared database deletion path.
			var logs bytes.Buffer
			workflowLogger := slog.New(slog.NewTextHandler(&logs, nil))
			workflowTester := tester.NewWorkflowTester[any](disconnectConnectionWorkflowV1, tester.WithLogger(workflowLogger))
			revoke := func(ctx context.Context, id apid.ID) error {
				clock := disconnectRetryClock{tclock.NewFakeClock(apctx.GetClock(ctx).Now())}
				return svc.revokeDisconnectConnectionCredentialsV1(apctx.WithClock(ctx, clock), id)
			}
			require.NoError(t, workflowTester.Registry().RegisterActivity(revoke,
				registry.WithName(ActivityNameDisconnectConnectionRevokeCredentialsV1)))
			require.NoError(t, workflowTester.Registry().RegisterActivity(svc.finalizeDisconnectConnectionV1,
				registry.WithName(ActivityNameDisconnectConnectionFinalizeV1)))
			workflowTester.Execute(ctx, disconnectConnectionWorkflowInputV1{ConnectionID: conn.Id, Timeout: time.Minute})

			// Disconnect succeeds and retires the token even when the
			// provider could not revoke it.
			require.True(t, workflowTester.WorkflowFinished())
			_, err = workflowTester.WorkflowResult()
			require.NoError(t, err)
			_, err = db.GetConnection(ctx, conn.Id)
			require.ErrorIs(t, err, database.ErrNotFound)
			_, err = db.GetOAuth2Token(ctx, conn.Id)
			require.ErrorIs(t, err, database.ErrNotFound)

			// Only an attempted, exhausted provider operation is a remote failure.
			if tc.supportsRevoke {
				require.Contains(t, logs.String(), "failed_remote_revocations=1")
				require.Contains(t, logs.String(), "workflows.execution.id=")
			} else {
				require.NotContains(t, logs.String(), "failed_remote_revocations")
			}
		})
	}
}

// This test asserts that the real workflow will invoke the activities that are part of it.
func TestDisconnectConnectionWorkflowV1ExecutesRegisteredActivities(t *testing.T) {
	connectionId := apid.New(apid.PrefixConnection)
	workflowTester := tester.NewWorkflowTester[any](disconnectConnectionWorkflowV1)

	revokeActivity := func(context.Context, apid.ID) error {
		return nil
	}
	finalizeActivity := func(context.Context, apid.ID) error {
		return nil
	}
	forceActivity := func(context.Context, apid.ID) error {
		return nil
	}

	revokeCall := workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectionRevokeCredentialsV1,
			revokeActivity,
			testifymock.Anything,
			connectionId,
		).
		Return(nil).
		Once()
	workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectionFinalizeV1,
			finalizeActivity,
			testifymock.Anything,
			connectionId,
		).
		Return(nil).
		Once().
		NotBefore(revokeCall)
	workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectionForceV1,
			forceActivity,
			testifymock.Anything,
			connectionId,
		).
		Return(nil).
		Maybe()

	workflowTester.Execute(context.Background(), disconnectConnectionWorkflowInputV1{
		ConnectionID: connectionId,
		Timeout:      time.Minute,
	})

	require.True(t, workflowTester.WorkflowFinished())
	_, err := workflowTester.WorkflowResult()
	require.NoError(t, err)
	workflowTester.AssertExpectations(t)
}

func TestDisconnectConnectionWorkflowV1ForcesOnTimeout(t *testing.T) {
	connectionId := apid.New(apid.PrefixConnection)
	workflowTester := tester.NewWorkflowTester[any](disconnectConnectionWorkflowV1)

	revokeActivity := func(context.Context, apid.ID) error {
		return nil
	}
	forceActivity := func(context.Context, apid.ID) error {
		return nil
	}

	// OnActivityByName uses revokeActivity to determine the activity signature;
	// the mock behavior comes from Run and Return. Keep the mock active well
	// beyond the workflow timeout so the timer wins deterministically instead of
	// racing an immediate mocked cancellation.
	workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectionRevokeCredentialsV1,
			revokeActivity,
			testifymock.Anything,
			connectionId,
		).
		Run(func(testifymock.Arguments) {
			time.Sleep(250 * time.Millisecond)
		}).
		Return(context.Canceled).
		Once()
	workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectionForceV1,
			forceActivity,
			testifymock.Anything,
			connectionId,
		).
		Return(nil).
		Once()

	workflowTester.Execute(context.Background(), disconnectConnectionWorkflowInputV1{
		ConnectionID: connectionId,
		Timeout:      25 * time.Millisecond,
	})

	require.True(t, workflowTester.WorkflowFinished())
	_, err := workflowTester.WorkflowResult()
	require.NoError(t, err)
	workflowTester.AssertExpectations(t)
}

// This test just verifies that the workflow and activities are registered with the correct durable names. This
// test can be removed once these names are removed, as part of the defined lifecycle for when workflow versions
// must be maintained.
func TestRegisterDisconnectConnectionWorkflowV1DurableNames(t *testing.T) {
	reg := registry.New()
	svc := &service{}

	require.NoError(t, svc.registerDisconnectConnectionWorkflow(reg))

	_, err := reg.GetWorkflow(WorkflowNameDisconnectConnectionV1)
	require.NoError(t, err)

	_, err = reg.GetActivity(ActivityNameDisconnectConnectionRevokeCredentialsV1)
	require.NoError(t, err)

	_, err = reg.GetActivity(ActivityNameDisconnectConnectionFinalizeV1)
	require.NoError(t, err)

	_, err = reg.GetActivity(ActivityNameDisconnectConnectionForceV1)
	require.NoError(t, err)
}
