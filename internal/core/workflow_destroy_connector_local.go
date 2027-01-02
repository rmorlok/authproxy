package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/cschleiden/go-workflows/activity"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
)

// destroyConnectorBatchSize bounds the work that must be repeated if an
// activity fails after committing only some of its local writes.
const destroyConnectorBatchSize = 50

// finalizeDestroyConnectorV1 attributes local cleanup to the execution
// that performed it, including a namespace workflow reusing this activity.
func (s *service) finalizeDestroyConnectorV1(ctx context.Context, id apid.ID) (bool, error) {
	return s.finalizeConnectorDestroy(ctx, id, activity.Logger(ctx))
}

// finalizeConnectorDestroy performs one local cleanup pass for a prepared
// connector. Both ordinary completion and timeout cleanup can repeat it until
// it returns true. An error leaves the committed work in place for a retry.
func (s *service) finalizeConnectorDestroy(ctx context.Context, id apid.ID, logger *slog.Logger) (bool, error) {
	// Only this specific blocker proves that the locked connector is already
	// destroying. A missing or unprepared connector must never lose connections.
	// A committed delete whose response was lost also succeeds here.
	err := s.db.FinalizeConnectorDestroy(ctx, id)
	if !errors.Is(err, database.ErrConnectorNotRetired) {
		return err == nil, err
	}

	// Each successful write removes the row from the next scan. Start at the
	// first page every time, without restricting namespaces, states or releases.
	connections := s.db.ListConnectionsBuilder().
		ForConnectorId(id).
		Limit(destroyConnectorBatchSize).
		FetchPage(ctx)
	if connections.Error != nil {
		return false, fmt.Errorf("list surviving connections: %w", connections.Error)
	}
	if len(connections.Results) > 0 {
		// Confirm the live set is empty on a fresh pass before archiving any
		// definitions a disconnect workflow may still need.
		return false, s.retireDestroyConnectorConnectionsV1(ctx, id, connections.Results, logger)
	}

	generations := s.db.ListConnectorGenerationsBuilder().
		ForId(id).
		ForStates([]database.ConnectorGenerationState{
			database.ConnectorGenerationStateDraft,
			database.ConnectorGenerationStatePrimary,
			database.ConnectorGenerationStateActive,
		}).
		Limit(destroyConnectorBatchSize).
		FetchPage(ctx)
	if generations.Error != nil {
		return false, fmt.Errorf("list unarchived generations: %w", generations.Error)
	}
	for _, generation := range generations.Results {
		err := s.db.SetConnectorGenerationState(ctx, id, generation.Generation, database.ConnectorGenerationStateArchived)
		if err != nil && !errors.Is(err, database.ErrNotFound) {
			return false, fmt.Errorf("archive generation %d: %w", generation.Generation, err)
		}
	}
	if generations.HasMore {
		return false, nil
	}

	// The transaction is authoritative even if the scans saw no blockers.
	err = s.db.FinalizeConnectorDestroy(ctx, id)
	if errors.Is(err, database.ErrConnectorNotRetired) {
		return false, nil
	}
	return err == nil, err
}

// retireDestroyConnectorConnectionsV1 retires a page of survivors through
// DeleteConnection so credentials and OAuth tokens disappear in the same
// transaction. A concurrent disconnect can remove a row between these calls.
func (s *service) retireDestroyConnectorConnectionsV1(
	ctx context.Context,
	id apid.ID,
	connections []database.Connection,
	logger *slog.Logger,
) error {
	forced, disconnected := 0, 0
	defer func() {
		if forced+disconnected > 0 {
			logger.InfoContext(ctx, "retired surviving connector connections locally",
				"connector_id", id, "forced_connections", forced, "already_disconnected", disconnected)
		}
	}()

	for _, conn := range connections {
		alreadyDisconnected := conn.State == database.ConnectionStateDisconnected
		if !alreadyDisconnected {
			err := s.db.SetConnectionState(ctx, conn.Id, database.ConnectionStateDisconnected)
			if errors.Is(err, database.ErrNotFound) {
				continue
			}
			if err != nil {
				return fmt.Errorf("force disconnect connection %s: %w", conn.Id, err)
			}
		}

		err := s.db.DeleteConnection(ctx, conn.Id)
		if errors.Is(err, database.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("delete connection %s: %w", conn.Id, err)
		}
		if alreadyDisconnected {
			disconnected++
		} else {
			forced++
		}
	}
	return nil
}
