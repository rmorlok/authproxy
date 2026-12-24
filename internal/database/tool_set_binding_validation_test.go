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
		BindingID:                f.binding.Id,
		ExpectedEpoch:            f.binding.Epoch,
		ExpectedSelectorRevision: f.toolSet.SelectorRevision,
		Generation:               f.request.Generation,
		Connector:                connector,
	}
}

// storeToolSetValidationConnector makes a live connector generation available
// for the connection to use, without publishing it as the primary.
func storeToolSetValidationConnector(t *testing.T, f *toolSetInventoryFixture, connector ConnectorGenerationId) {
	t.Helper()
	require.NoError(t, f.db.UpsertConnectorGeneration(f.ctx, &ConnectorWithDefinition{
		Id:                  connector.Id,
		Namespace:           f.connection.Namespace,
		Generation:          connector.Generation,
		State:               ConnectorGenerationStateDraft,
		EncryptedDefinition: f.request.Tools[0].EncryptedDefinition,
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
	listBinding := func() ToolSetBindingListing {
		page := f.db.ListToolSetBindingsBuilder().
			ForConnectionId(f.connection.Id).
			ForToolSetNamespaceMatchers([]string{f.toolSet.Namespace}).
			FetchPage(f.ctx)
		require.NoError(t, page.Error)
		require.Len(t, page.Results, 1)
		return page.Results[0]
	}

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

	// The listing returns the recorded failure and its matching current context.
	listing := listBinding()
	requireToolSetValidationObservation(t, listing.PendingValidationFailure, attempt, firstAt)
	require.Equal(t, attempt.ExpectedSelectorRevision, listing.CurrentSelectorRevision)
	require.Equal(t, &attempt.Generation, listing.CurrentPrimaryGeneration)
	require.Equal(t, ConnectionStateConfigured, listing.ConnectionState)
	require.Equal(t, attempt.Connector, listing.ConnectionConnector)

	// A later repeat against the same inputs keeps the first observation time.
	require.NoError(t, f.db.RecordToolSetBindingValidationFailure(secondCtx, attempt))
	require.Equal(t, pending, readInventoryBindingForTest(t, f))

	// A new primary changes the current listing context before the next attempt.
	generation, err := f.db.CreateToolSetGeneration(secondCtx, f.toolSet.Id, f.request.Tools[0].EncryptedDefinition)
	require.NoError(t, err)
	_, err = f.db.PublishToolSetGeneration(secondCtx, f.toolSet.Id, generation.Generation, generation.Revision)
	require.NoError(t, err)
	listing = listBinding()
	require.Equal(t, &generation.Generation, listing.CurrentPrimaryGeneration)
	requireToolSetValidationObservation(t, listing.PendingValidationFailure, attempt, firstAt)

	// Only an attempt for the current primary can replace the observation.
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

// TestToolSetBindingListingWithoutPrimary checks that a ToolSet can list
// pending bindings before any of its generations have been published.
func TestToolSetBindingListingWithoutPrimary(t *testing.T) {
	ctx, db, toolSet, connection := toolSetBindingParentsForTest(t)
	binding, err := db.CreateToolSetBinding(ctx, toolSet.Id, connection.Id, toolSet.SelectorRevision)
	require.NoError(t, err)

	// The pending assignment is visible and the primary is absent.
	page := db.ListToolSetBindingsBuilder().
		ForToolSetId(toolSet.Id).
		ForToolSetNamespaceMatchers([]string{toolSet.Namespace}).
		FetchPage(ctx)
	require.NoError(t, page.Error)
	require.Len(t, page.Results, 1)
	require.Equal(t, binding.Id, page.Results[0].Id)
	require.Nil(t, page.Results[0].CurrentPrimaryGeneration)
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
			// Advance the revision without changing membership so the validation attempt is stale.
			_, err := f.db.WriteToolSetRelease(f.ctx, f.toolSet.Id, ToolSetReleaseWrite{
				Selector:                 &f.toolSet.ConnectionSelector,
				ExpectedSelectorRevision: f.toolSet.SelectorRevision,
			})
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
