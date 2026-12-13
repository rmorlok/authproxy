package database

import (
	"context"
	"database/sql"
	"fmt"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
)

// ToolSetBindingValidationAttempt identifies the pending assignment and the
// published templates and connector helpers used for one validation attempt.
type ToolSetBindingValidationAttempt struct {
	BindingID apid.ID
	// ExpectedEpoch identifies the pending state of this binding lifetime.
	ExpectedEpoch uint64
	// ExpectedSelectorRevision identifies the selection policy at validation.
	ExpectedSelectorRevision uint64
	// Generation is the ToolSet primary release that was validated.
	Generation uint64
	// Connector is the connection's connector and generation at validation.
	Connector ConnectorGenerationId
}

// RecordToolSetBindingValidationFailure records an authored template failure
// for a pending binding. It uses the installation checks so a stale attempt
// cannot overwrite status after a selection, release, connector, or binding
// change. A repeated observation of the same context keeps its original time.
// Successful inventory installation clears the observation atomically.
func (s *service) RecordToolSetBindingValidationFailure(
	ctx context.Context,
	attempt ToolSetBindingValidationAttempt,
) error {
	if err := validateToolSetInventoryCapture(
		attempt.BindingID,
		attempt.ExpectedEpoch,
		attempt.ExpectedSelectorRevision,
		attempt.Generation,
		&attempt.Connector,
	); err != nil {
		return err
	}

	// Locate the immutable parent pair before acquiring the membership locks.
	identity, err := s.getToolSetBinding(
		ctx,
		s.db,
		sq.Eq{"b.id": attempt.BindingID},
		false, // requireLiveParents
	)
	if err != nil {
		return err
	}

	return s.transaction(ctx, func(tx *sql.Tx) error {
		binding, err := s.lockToolSetInventoryBinding(
			ctx,
			tx,
			identity,
			attempt.ExpectedEpoch,
			attempt.ExpectedSelectorRevision,
		)
		if err != nil {
			return err
		}

		if binding.AppliedGeneration != nil || binding.InventoryRevision != 0 {
			return ErrToolSetBindingInventoryConflict
		}

		if _, err := s.toolSetInventoryNamespace(
			ctx,
			tx,
			binding,
			&attempt.Connector,
		); err != nil {
			return err
		}

		if err := s.checkToolSetInventoryGeneration(
			ctx,
			tx,
			binding.ToolSetId,
			attempt.Generation,
			false, // allowActive
		); err != nil {
			return err
		}

		failure := ToolSetBindingValidationFailure{
			Generation:          attempt.Generation,
			SelectorRevision:    attempt.ExpectedSelectorRevision,
			ConnectorID:         attempt.Connector.Id,
			ConnectorGeneration: attempt.Connector.Generation,
		}
		if previous := binding.PendingValidationFailure; previous != nil {
			failure.ObservedAt = previous.ObservedAt
			if failure == *previous {
				return nil
			}
		}
		failure.ObservedAt = apctx.GetNowUtcMicrosecond(ctx)

		// The parent locks serialize this observation with installation and
		// deletion. The inventory epoch stays available for a successful attempt.
		_, err = s.sq.Update(ToolSetBindingsTable).
			Set("pending_validation_failure", failure).
			Where(sq.Eq{"id": binding.Id}).
			RunWith(tx).ExecContext(ctx)
		if err != nil {
			return fmt.Errorf("failed to record toolset binding validation failure: %w", err)
		}
		
		return nil
	})
}
