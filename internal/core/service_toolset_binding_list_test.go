package core

import (
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/stretchr/testify/require"
)

// TestConnectionToolSetBindingResource projects pending and installed rows into
// the status contract, and both results pass response validation.
func TestConnectionToolSetBindingResource(t *testing.T) {
	updatedAt := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	row := database.ToolSetBindingListing{
		ToolSetBinding: database.ToolSetBinding{
			Id:           apid.New(apid.PrefixToolSetBinding),
			ToolSetId:    apid.New(apid.PrefixToolSet),
			ConnectionId: apid.New(apid.PrefixConnection),
			Epoch:        1,
			UpdatedAt:    updatedAt,
		},
		ConnectionNamespace: "root.acme.team",
		ConnectionState:     database.ConnectionStateConfigured,
		ToolSetNamespace:    "root.acme",
		ToolSetName:         common.ResourceName("calendar-tools"),
	}

	t.Run("pending reports no generation", func(t *testing.T) {
		resource := (&connectionToolSetBinding{row: row}).GetResource()
		require.NoError(t, resource.Validate(nil))

		require.Nil(t, resource.Status.AppliedGeneration)
		require.Equal(t, []meta.Condition{{
			Type:               schemaapi.ToolSetBindingConditionInstalled,
			Status:             meta.ConditionFalse,
			LastTransitionTime: updatedAt,
			Reason:             schemaapi.ToolSetBindingReasonInventoryPending,
		}}, resource.Status.Conditions)
	})

	t.Run("installed reports the applied generation", func(t *testing.T) {
		// Installation pins a generation and an inventory revision together.
		generation := uint64(3)
		installed := row
		installed.AppliedGeneration = &generation
		installed.InventoryRevision = 2
		// Installation status describes the retained inventory even while the connection is disabled.
		installed.ConnectionState = database.ConnectionStateDisabled

		resource := (&connectionToolSetBinding{row: installed}).GetResource()
		require.NoError(t, resource.Validate(nil))

		require.Equal(t, generation, *resource.Status.AppliedGeneration)
		require.Equal(t, []meta.Condition{{
			Type:               schemaapi.ToolSetBindingConditionInstalled,
			Status:             meta.ConditionTrue,
			ObservedGeneration: generation,
			LastTransitionTime: updatedAt,
			Reason:             schemaapi.ToolSetBindingReasonInventoryInstalled,
		}}, resource.Status.Conditions)

		// The response owns its generation pointer.
		*resource.Status.AppliedGeneration = 9
		require.Equal(t, uint64(3), generation)
	})
}

// TestConnectionToolSetBindingValidationReason projects a failed observation
// only for a pending binding with the same validation inputs.
func TestConnectionToolSetBindingValidationReason(t *testing.T) {
	createdAt := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	primary, nextPrimary := uint64(3), uint64(4)
	connectorID := apid.New(apid.PrefixConnector)
	row := database.ToolSetBindingListing{
		ToolSetBinding: database.ToolSetBinding{
			ToolSetId:    apid.New(apid.PrefixToolSet),
			ConnectionId: apid.New(apid.PrefixConnection),
			UpdatedAt:    createdAt,
			PendingValidationFailure: &database.ToolSetBindingValidationFailure{
				Generation: primary, SelectorRevision: 2, ConnectorID: connectorID,
				ConnectorGeneration: 4, ObservedAt: createdAt.Add(time.Hour),
			},
		},
		ConnectionNamespace:      "root.acme.team",
		ToolSetNamespace:         "root.acme",
		ToolSetName:              "calendar-tools",
		ConnectionState:          database.ConnectionStateConfigured,
		ConnectionConnector:      database.ConnectorGenerationId{Id: connectorID, Generation: 4},
		CurrentPrimaryGeneration: &primary,
		CurrentSelectorRevision:  2,
	}
	base := meta.Condition{
		Type:               schemaapi.ToolSetBindingConditionInstalled,
		Status:             meta.ConditionFalse,
		LastTransitionTime: createdAt,
		Reason:             schemaapi.ToolSetBindingReasonInventoryPending,
	}

	// A current failure adds a safe reason and the attempted release while
	// Installed remains False with the original transition time.
	resource := (&connectionToolSetBinding{row: row}).GetResource()
	require.NoError(t, resource.Validate(nil))
	require.Nil(t, resource.Status.AppliedGeneration)
	want := base
	want.Reason = schemaapi.ToolSetBindingReasonTemplateValidationFailed
	want.Message = "A ToolSet template failed validation for this connection."
	want.ObservedGeneration = primary
	require.Equal(t, []meta.Condition{want}, resource.Status.Conditions)

	for _, change := range []struct {
		name string
		edit func(*database.ToolSetBindingListing)
	}{
		{"new primary", func(row *database.ToolSetBindingListing) { row.CurrentPrimaryGeneration = &nextPrimary }},
		{"no primary", func(row *database.ToolSetBindingListing) { row.CurrentPrimaryGeneration = nil }},
		{"selector update", func(row *database.ToolSetBindingListing) { row.CurrentSelectorRevision++ }},
		{"connector switch", func(row *database.ToolSetBindingListing) { row.ConnectionConnector.Id = apid.New(apid.PrefixConnector) }},
		{"connector generation migration", func(row *database.ToolSetBindingListing) { row.ConnectionConnector.Generation++ }},
	} {
		t.Run(change.name, func(t *testing.T) {
			// An observation for different inputs no longer explains the pending binding.
			stale := row
			change.edit(&stale)
			resource := (&connectionToolSetBinding{row: stale}).GetResource()
			require.Nil(t, resource.Status.AppliedGeneration)
			require.Equal(t, []meta.Condition{base}, resource.Status.Conditions)
		})
	}

	for _, state := range []database.ConnectionState{
		database.ConnectionStateSetup, database.ConnectionStateDisabled,
		database.ConnectionStateDisconnecting, database.ConnectionStateDisconnected,
	} {
		t.Run(string(state), func(t *testing.T) {
			// Connection readiness takes precedence over a recorded validation failure.
			unready := row
			unready.ConnectionState = state
			resource := (&connectionToolSetBinding{row: unready}).GetResource()
			require.NoError(t, resource.Validate(nil))
			require.Nil(t, resource.Status.AppliedGeneration)
			want := base
			want.Reason = schemaapi.ToolSetBindingReasonConnectionNotReady
			want.Message = "The connection must be configured before the ToolSet inventory can be installed."
			require.Equal(t, []meta.Condition{want}, resource.Status.Conditions)
		})
	}
}
