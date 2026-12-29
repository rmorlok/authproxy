package database

import (
	"context"
	"database/sql"
	"errors"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/config"
)

// ErrConnectorDestroying rejects work that would reopen a retiring connector.
var ErrConnectorDestroying = errors.New("connector is being destroyed")

// ErrConnectorNotRetired tells the workflow to check for remaining connections
// and unarchived generations before retrying finalization.
var ErrConnectorNotRetired = errors.New("connector still has live connections or unarchived generations")

// lockConnector reads the logical connector under a lock held until tx ends.
// Admission shares the row, while lifecycle changes need a write lock. Include
// tombstones so callers can distinguish a completed delete from an unknown ID.
func (s *service) lockConnector(
	ctx context.Context,
	tx *sql.Tx,
	id apid.ID,
	lock rowLockMode,
) (*Connector, error) {
	if id.IsNil() {
		return nil, errors.New("connector id is required")
	}

	var c Connector
	read := func() error {
		return s.lockRow(
			ctx,
			tx,
			ConnectorsTable,
			sq.Eq{"id": id},
			lock,
			c.cols()...,
		).
			Scan(c.fields()...)
	}

	err := read()
	if errors.Is(err, sql.ErrNoRows) && s.
		cfg.GetProvider() == config.DatabaseProviderPostgres {
		// Connections may precede provisioning. With no row to lock,
		// coordinate readers and the first insert on this ID, then read
		// again in case provisioning committed while we waited.
		fn := "pg_advisory_xact_lock"
		if lock == rowLockForShare {
			fn = "pg_advisory_xact_lock_shared"
		}
		if _, err := s.sq.
			Select().
			Column(sq.Expr(fn+"(hashtextextended(?, 0))", "connector:"+id.String())).
			RunWith(tx).
			ExecContext(ctx); err != nil {
			return nil, err
		}
		err = read()
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	return &c, nil
}

// lockWritableConnector acquires the logical row before a user mutation and
// rejects missing, deleted and retiring connectors.
func (s *service) lockWritableConnector(
	ctx context.Context,
	tx *sql.Tx,
	id apid.ID,
) (*Connector, error) {
	c, err := s.lockConnector(ctx, tx, id, rowLockForNoKeyUpdate)
	if err != nil {
		return nil, err
	}

	if err := c.checkWritable(); err != nil {
		return nil, err
	}

	return c, nil
}

// checkWritable rejects a locked connector whose teardown has begun. A missing
// primary removes it from the marketplace but still allows edits and pinned use.
func (c *Connector) checkWritable() error {
	if c.DeletedAt != nil {
		return ErrNotFound
	}

	switch c.State {
	case ConnectorStateDraft,
		ConnectorStateActive,
		ConnectorStateArchived:
		return nil
	case ConnectorStateDestroying:
		return ErrConnectorDestroying
	default:
		return ErrProtected
	}
}

// connectorLabelsForAdmission holds the parent lock through the connection
// write, including when the caller pinned a generation before preparation.
// Historically a connection may precede provisioning of its connector. Only
// a genuinely absent parent has that behavior, never a tombstone.
func (s *service) connectorLabelsForAdmission(
	ctx context.Context,
	tx *sql.Tx,
	id apid.ID,
) (Labels, error) {
	c, err := s.lockConnector(ctx, tx, id, rowLockForShare)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	if err := c.checkWritable(); err != nil {
		return nil, err
	}

	return c.Labels, nil
}

// PrepareConnectorDestroy closes admission across all generations and records
// one State change for the logical connector. Both lifecycle and release
// changes commit together, so a retry never repeats the transition.
func (s *service) PrepareConnectorDestroy(
	ctx context.Context,
	id apid.ID,
) error {
	if err := id.ValidatePrefix(apid.PrefixConnector); err != nil {
		return err
	}

	return s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		c, err := s.lockConnector(ctx, tx, id, rowLockForNoKeyUpdate)
		if err != nil {
			return err
		}

		if c.DeletedAt == nil && c.State == ConnectorStateDestroying {
			return nil
		}

		if err := c.checkWritable(); err != nil {
			return err
		}

		// Keep previously published definitions active until their connections
		// finish disconnecting. Drafts can be archived immediately.
		now := apctx.GetNowUtcMicrosecond(ctx)
		_, err = s.sq.Update(ConnectorGenerationsTable).
			Set(
				"state",
				sq.Expr(
					"CASE WHEN state = ? THEN ? ELSE ? END",
					ConnectorGenerationStateDraft,
					ConnectorGenerationStateArchived,
					ConnectorGenerationStateActive,
				),
			).
			Set("updated_at", now).
			Where(sq.Eq{
				"connector_id": id,
				"deleted_at":   nil,
				"state": []ConnectorGenerationState{
					ConnectorGenerationStateDraft,
					ConnectorGenerationStatePrimary,
				},
			}).
			RunWith(tx).
			ExecContext(ctx)
		if err != nil {
			return err
		}

		_, err = changes.updateOneAndRecord(
			s.sq.Update(ConnectorsTable).
				Set("state", ConnectorStateDestroying).
				Set("updated_at", now).
				Where(sq.Eq{
					"id":         id,
					"deleted_at": nil,
				}),
			resourceChangeTarget{
				Kind:       ResourceChangeKindConnector,
				ResourceId: id,
				Aspects:    ResourceChangeAspectState,
			},
		)
		return err
	})
}

// FinalizeConnectorDestroy soft-deletes a prepared connector only once every
// generation is archived and every connection is soft-deleted. A committed
// finalization can be retried after a lost workflow activity result.
func (s *service) FinalizeConnectorDestroy(ctx context.Context, id apid.ID) error {
	if err := id.ValidatePrefix(apid.PrefixConnector); err != nil {
		return err
	}

	return s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		c, err := s.lockConnector(ctx, tx, id, rowLockForNoKeyUpdate)
		if err != nil {
			return err
		}

		// Older direct deletes also have state destroyed. Accept a retry
		// only if the stored rows satisfy the destroy postconditions.
		deleted := c.DeletedAt != nil
		if (deleted && c.State != ConnectorStateDestroyed) ||
			(!deleted && c.State != ConnectorStateDestroying) {
			return ErrProtected
		}

		// Every admission path locks the connector. A fresh read now sees
		// earlier writers and no new connection can slip in before commit.
		// Check rows directly, including disconnected survivors in other
		// namespaces that ordinary discovery or generation joins could hide.
		live := sq.Eq{"connector_id": id, "deleted_at": nil}
		connections := s.sq.
			Select("1").
			From(ConnectionsTable).
			Where(live)
		generations := s.sq.
			Select("1").
			From(ConnectorGenerationsTable).
			Where(sq.Eq{"connector_id": id})

		unarchived := sq.NotEq{"state": ConnectorGenerationStateArchived}

		if deleted {
			// Every generation retired by a successful finalization must
			// have been archived and soft-deleted in that transaction.
			generations = generations.Where(sq.Or{
				sq.Eq{"deleted_at": nil},
				sq.And{
					sq.Eq{"deleted_at": *c.DeletedAt},
					unarchived,
				},
			})
		} else {
			generations = generations.
				Where(sq.Eq{"deleted_at": nil}).
				Where(unarchived)
		}

		var blocked bool
		err = s.sq.
			Select().
			Column(
				sq.Expr(
					"EXISTS (?) OR EXISTS (?)",
					connections.PlaceholderFormat(sq.Question),
					generations.PlaceholderFormat(sq.Question),
				),
			).
			RunWith(tx).
			QueryRowContext(ctx).
			Scan(&blocked)
		if err != nil {
			return err
		}

		if deleted {
			if blocked {
				return ErrProtected
			}
			return nil
		}

		if blocked {
			return ErrConnectorNotRetired
		}

		return s.deleteConnectorTx(ctx, changes, id)
	})
}
