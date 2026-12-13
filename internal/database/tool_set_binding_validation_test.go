package database

import (
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/stretchr/testify/require"
)

// pendingToolSetValidationForTest sets up the live connector generation used
// by a pending explicit ToolSet inventory and captures all validation fences.
func pendingToolSetValidationForTest(t *testing.T) (*toolSetInventoryFixture, ToolSetBindingValidationAttempt) {
	t.Helper()
	f := explicitInventoryForTest(t, 1)
	connector := ConnectorGenerationId{Id: f.connection.ConnectorId, Generation: f.connection.ConnectorGeneration}
	storeToolSetValidationConnector(t, f, connector)
	f.request.ExpectedConnector = &connector
	return f, ToolSetBindingValidationAttempt{
		BindingID: f.binding.Id, ExpectedEpoch: f.binding.Epoch, ExpectedSelectorRevision: f.toolSet.SelectorRevision,
		Generation: f.request.Generation, Connector: connector,
	}
}

// storeToolSetValidationConnector makes a live connector generation available
// for the connection to use, without publishing it as the primary.
func storeToolSetValidationConnector(t *testing.T, f *toolSetInventoryFixture, connector ConnectorGenerationId) {
	t.Helper()
	require.NoError(t, f.db.UpsertConnectorGeneration(f.ctx, &ConnectorWithDefinition{
		Id: connector.Id, Namespace: f.connection.Namespace, Generation: connector.Generation,
		State: ConnectorGenerationStateDraft, EncryptedDefinition: f.request.Tools[0].EncryptedDefinition,
	}))
}

// switchToolSetValidationConnector changes the connection's helper generation
// while leaving the previous one live and the binding selected.
func switchToolSetValidationConnector(t *testing.T, f *toolSetInventoryFixture, connector ConnectorGenerationId) {
	t.Helper()
	storeToolSetValidationConnector(t, f, connector)
	_, err := f.db.UpdateConnectionForGenerationMigration(f.ctx, ConnectionGenerationMigrationUpdate{
		Id: f.connection.Id, ConnectorId: connector.Id, ConnectorGeneration: connector.Generation,
		UserLabels: map[string]string{"env": "prod"},
	})
	require.NoError(t, err)
}

// requireToolSetValidationObservation checks the stored attempt context and its
// observation time at the shared SQLite and PostgreSQL timestamp precision.
func requireToolSetValidationObservation(
	t *testing.T,
	failure *ToolSetBindingValidationFailure,
	attempt ToolSetBindingValidationAttempt,
	observedAt time.Time,
) {
	t.Helper()
	require.NotNil(t, failure)
	require.Equal(t, attempt.Generation, failure.Generation)
	require.Equal(t, attempt.ExpectedSelectorRevision, failure.SelectorRevision)
	require.Equal(t, attempt.Connector.Id, failure.ConnectorID)
	require.Equal(t, attempt.Connector.Generation, failure.ConnectorGeneration)
	require.True(t, observedAt.Truncate(time.Microsecond).Equal(failure.ObservedAt))
}

// TestToolSetBindingValidationFailureLifecycle checks observation, repeated
// delivery, replacement by a current attempt, and atomic clearing on install.
func TestToolSetBindingValidationFailureLifecycle(t *testing.T) {
	f, attempt := pendingToolSetValidationForTest(t)
	firstAt := time.Date(2026, 10, 30, 12, 0, 0, 123456789, time.UTC)
	secondAt := firstAt.Add(time.Hour)
	secondCtx := apctx.WithFixedClock(f.ctx, secondAt)

	// A failed validation carries its captured context without creating Tools
	// or advancing any inventory or binding counters.
	require.NoError(t, f.db.RecordToolSetBindingValidationFailure(apctx.WithFixedClock(f.ctx, firstAt), attempt))
	pending, err := f.db.GetToolSetBinding(f.ctx, f.binding.Id)
	require.NoError(t, err)
	requireToolSetValidationObservation(t, pending.PendingValidationFailure, attempt, firstAt)
	require.Equal(t, f.binding.Epoch, pending.Epoch)
	require.Nil(t, pending.AppliedGeneration)
	require.Zero(t, pending.InventoryRevision)
	toolID := f.request.Tools[0].Tool.Id
	_, err = f.db.GetTool(f.ctx, toolID)
	require.ErrorIs(t, err, ErrNotFound)

	// The observation is available in the existing connection-scoped listing.
	page := f.db.ListToolSetBindingsBuilder().ForConnectionId(f.connection.Id).
		ForToolSetNamespaceMatchers([]string{f.toolSet.Namespace}).FetchPage(f.ctx)
	require.NoError(t, page.Error)
	require.Len(t, page.Results, 1)
	requireToolSetValidationObservation(t, page.Results[0].PendingValidationFailure, attempt, firstAt)

	// A later repeat against the same inputs keeps the first observation time.
	require.NoError(t, f.db.RecordToolSetBindingValidationFailure(secondCtx, attempt))
	require.Equal(t, pending, readInventoryBindingForTest(t, f))

	// After a new primary is published only a current attempt may replace it.
	generation, err := f.db.CreateToolSetGeneration(secondCtx, f.toolSet.Id, f.request.Tools[0].EncryptedDefinition)
	require.NoError(t, err)
	_, err = f.db.PublishToolSetGeneration(secondCtx, f.toolSet.Id, generation.Generation, generation.Revision)
	require.NoError(t, err)
	current := attempt
	current.Generation = generation.Generation
	require.NoError(t, f.db.RecordToolSetBindingValidationFailure(secondCtx, current))
	require.ErrorIs(t, f.db.RecordToolSetBindingValidationFailure(secondCtx, attempt), ErrToolSetInventoryGenerationConflict)
	observed := readInventoryBindingForTest(t, f)
	requireToolSetValidationObservation(t, observed.PendingValidationFailure, current, secondAt)

	// Installation clears the observation and fences both a delayed attempt
	// and one submitted with the new epoch for an already installed binding.
	f.request.Generation = generation.Generation
	installed, err := f.db.InstallExplicitToolSetInventory(apctx.WithFixedClock(f.ctx, secondAt.Add(time.Hour)), f.request)
	require.NoError(t, err)
	require.Nil(t, installed.PendingValidationFailure)
	require.Equal(t, observed.Epoch+1, installed.Epoch)
	require.Equal(t, generation.Generation, *installed.AppliedGeneration)
	require.ErrorIs(t, f.db.RecordToolSetBindingValidationFailure(f.ctx, current), ErrToolSetBindingEpochConflict)
	current.ExpectedEpoch = installed.Epoch
	require.ErrorIs(t, f.db.RecordToolSetBindingValidationFailure(f.ctx, current), ErrToolSetBindingInventoryConflict)
	require.Nil(t, readInventoryBindingForTest(t, f).PendingValidationFailure)
	_, err = f.db.GetCurrentToolRevision(f.ctx, toolID)
	require.NoError(t, err)
}

// TestToolSetBindingValidationFailureFences checks that changed inputs and
// deleted parents leave the pending binding and its inventory untouched.
func TestToolSetBindingValidationFailureFences(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(t *testing.T, f *toolSetInventoryFixture, attempt *ToolSetBindingValidationAttempt)
		want error
	}{
		{"epoch", func(_ *testing.T, _ *toolSetInventoryFixture, attempt *ToolSetBindingValidationAttempt) {
			attempt.ExpectedEpoch++
		}, ErrToolSetBindingEpochConflict},
		{"selector", func(t *testing.T, f *toolSetInventoryFixture, _ *ToolSetBindingValidationAttempt) {
			_, err := f.db.UpdateToolSetConnectionSelector(f.ctx, f.toolSet.Id, f.toolSet.SelectorRevision, f.toolSet.ConnectionSelector)
			require.NoError(t, err)
		}, ErrToolSetSelectorRevisionConflict},
		{"membership", func(t *testing.T, f *toolSetInventoryFixture, _ *ToolSetBindingValidationAttempt) {
			_, err := f.db.UpdateConnectionLabels(f.ctx, f.connection.Id, map[string]string{"env": "dev"})
			require.NoError(t, err)
		}, ErrToolSetBindingMembershipConflict},
		{"readiness", func(t *testing.T, f *toolSetInventoryFixture, _ *ToolSetBindingValidationAttempt) {
			require.NoError(t, f.db.SetConnectionState(f.ctx, f.connection.Id, ConnectionStateDisconnected))
		}, ErrToolSetInventoryConnectionNotReady},
		{"connector id", func(t *testing.T, f *toolSetInventoryFixture, attempt *ToolSetBindingValidationAttempt) {
			connector := attempt.Connector
			connector.Id = apid.New(apid.PrefixConnector)
			switchToolSetValidationConnector(t, f, connector)
		}, ErrToolSetInventoryConnectionChanged},
		{"connector generation", func(t *testing.T, f *toolSetInventoryFixture, attempt *ToolSetBindingValidationAttempt) {
			connector := attempt.Connector
			connector.Generation++
			switchToolSetValidationConnector(t, f, connector)
		}, ErrToolSetInventoryConnectionChanged},
		{"connector deleted", func(t *testing.T, f *toolSetInventoryFixture, attempt *ToolSetBindingValidationAttempt) {
			require.NoError(t, f.db.DeleteConnector(f.ctx, attempt.Connector.Id))
		}, ErrToolSetInventoryConnectionChanged},
		{"connection deleted", func(t *testing.T, f *toolSetInventoryFixture, _ *ToolSetBindingValidationAttempt) {
			require.NoError(t, f.db.DeleteConnection(f.ctx, f.connection.Id))
		}, ErrNotFound},
		{"toolset deleted", func(t *testing.T, f *toolSetInventoryFixture, _ *ToolSetBindingValidationAttempt) {
			require.NoError(t, f.db.DeleteToolSet(f.ctx, f.toolSet.Id))
		}, ErrNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Break one captured assumption before the attempt is recorded.
			f, attempt := pendingToolSetValidationForTest(t)
			test.edit(t, f, &attempt)
			before := readInventoryBindingForTest(t, f)
			require.ErrorIs(t, f.db.RecordToolSetBindingValidationFailure(f.ctx, attempt), test.want)
			require.Equal(t, before, readInventoryBindingForTest(t, f))
		})
	}
}
