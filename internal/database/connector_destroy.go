package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"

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

// lockAdmissionRow reads a connection or connector by ID and holds its lock
// through commit. SQLite needs a write before the first read to avoid a
// snapshot upgrade. The neutral assignment does not change stored metadata.
func (s *service) lockAdmissionRow(
	ctx context.Context, tx *sql.Tx, table string, where sq.Eq, pgLock string, columns ...string,
) sq.RowScanner {
	if s.cfg.GetProvider() == config.DatabaseProviderSqlite {
		return s.sq.Update(table).
			Set("updated_at", sq.Expr("updated_at")).
			Where(where).
			Suffix("RETURNING " + strings.Join(columns, ", ")).
			RunWith(tx).QueryRowContext(ctx)
	}
	return s.sq.Select(columns...).From(table).Where(where).Suffix(pgLock).
		RunWith(tx).QueryRowContext(ctx)
}

// lockConnector reads the logical connector under a lock held until tx ends.
// Admission shares the row, while lifecycle changes need a write lock. Include
// tombstones so callers can distinguish a completed delete from an unknown ID.
func (s *service) lockConnector(ctx context.Context, tx *sql.Tx, id apid.ID, lock string) (*Connector, error) {
	if id.IsNil() {
		return nil, errors.New("connector id is required")
	}
	var c Connector
	read := func() error {
		return s.lockAdmissionRow(ctx, tx, ConnectorsTable, sq.Eq{"id": id}, lock, c.cols()...).Scan(c.fields()...)
	}
	err := read()
	if errors.Is(err, sql.ErrNoRows) && s.cfg.GetProvider() == config.DatabaseProviderPostgres {
		// Connections may precede provisioning. With no row to lock,
		// coordinate readers and the first insert on this ID, then read
		// again in case provisioning committed while we waited.
		fn := "pg_advisory_xact_lock"
		if lock == "FOR SHARE" {
			fn = "pg_advisory_xact_lock_shared"
		}
		if _, err := s.sq.Select().Column(sq.Expr(fn+"(hashtextextended(?, 0))", "connector:"+id.String())).
			RunWith(tx).ExecContext(ctx); err != nil {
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
func (s *service) lockWritableConnector(ctx context.Context, tx *sql.Tx, id apid.ID) (*Connector, error) {
	c, err := s.lockConnector(ctx, tx, id, s.rowWriteLock())
	if err != nil {
		return nil, err
	}
	if err := c.checkWritable(); err != nil {
		return nil, err
	}
	return c, nil
}

// checkWritable rejects a locked connector whose teardown has begun.
func (c *Connector) checkWritable() error {
	if c.DeletedAt != nil {
		return ErrNotFound
	}
	if c.Destroying {
		return ErrConnectorDestroying
	}
	return nil
}

// connectorLabelsForAdmission holds the parent lock through the connection
// write, including when the caller pinned a generation before preparation.
// Historically a connection may precede provisioning of its connector. Only
// a genuinely absent parent has that behavior, never a tombstone.
func (s *service) connectorLabelsForAdmission(ctx context.Context, tx *sql.Tx, id apid.ID) (Labels, error) {
	c, err := s.lockConnector(ctx, tx, id, "FOR SHARE")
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
// one State change for the logical connector. The flag and the generation
// transitions commit together, so a retry never repeats the transition.
func (s *service) PrepareConnectorDestroy(ctx context.Context, id apid.ID) error {
	if err := id.ValidatePrefix(apid.PrefixConnector); err != nil {
		return err
	}
	return s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		c, err := s.lockConnector(ctx, tx, id, s.rowWriteLock())
		if err != nil {
			return err
		}
		if c.DeletedAt != nil {
			return ErrNotFound
		}
		if c.Destroying {
			return nil
		}

		// Keep previously published definitions active until their connections
		// finish disconnecting. Drafts can be archived immediately.
		now := apctx.GetNowUtcMicrosecond(ctx)
		_, err = s.sq.Update(ConnectorGenerationsTable).
			Set("state", sq.Expr("CASE WHEN state = ? THEN ? ELSE ? END",
				ConnectorGenerationStateDraft, ConnectorGenerationStateArchived, ConnectorGenerationStateActive)).
			Set("updated_at", now).
			Where(sq.Eq{
				"connector_id": id,
				"deleted_at":   nil,
				"state":        []ConnectorGenerationState{ConnectorGenerationStateDraft, ConnectorGenerationStatePrimary},
			}).
			RunWith(tx).ExecContext(ctx)
		if err != nil {
			return err
		}

		_, err = changes.updateOneAndRecord(
			s.sq.Update(ConnectorsTable).
				Set("destroying", true).Set("updated_at", now).
				Where(sq.Eq{"id": id, "deleted_at": nil}),
			resourceChangeTarget{Kind: ResourceChangeKindConnector, ResourceId: id, Aspects: ResourceChangeAspectState},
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
		c, err := s.lockConnector(ctx, tx, id, s.rowWriteLock())
		if err != nil {
			return err
		}
		if !c.Destroying {
			return ErrProtected
		}
		if c.DeletedAt != nil {
			return nil
		}

		// Every admission path locks the connector. A fresh read now sees
		// earlier writers and no new connection can slip in before commit.
		// Check rows directly, including disconnected survivors in other
		// namespaces that ordinary discovery or generation joins could hide.
		live := sq.Eq{"connector_id": id, "deleted_at": nil}
		connections := s.sq.Select("1").From(ConnectionsTable).Where(live)
		generations := s.sq.Select("1").From(ConnectorGenerationsTable).Where(live).
			Where(sq.NotEq{"state": ConnectorGenerationStateArchived})
		var blocked bool
		err = s.sq.Select().Column(sq.Expr("EXISTS (?) OR EXISTS (?)",
			connections.PlaceholderFormat(sq.Question), generations.PlaceholderFormat(sq.Question))).
			RunWith(tx).QueryRowContext(ctx).Scan(&blocked)
		if err != nil {
			return err
		}
		if blocked {
			return ErrConnectorNotRetired
		}
		return s.deleteConnectorTx(ctx, changes, id)
	})
}
