package database

import (
	"context"
	"database/sql"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
)

// tablesToPurge lists all tables that use soft deletes via a deleted_at column.
var tablesToPurge = []string{
	ActorTable,
	ConnectionsTable,
	ConnectionCredentialsTable,
	ConnectorsTable,
	DataEncryptionKeysTable,
	KeysTable,
	NamespacesTable,
	OAuth2TokensTable,
}

// PurgeSoftDeletedRecords hard-deletes all soft-deleted records where deleted_at is before olderThan.
// Deletes are performed in a single transaction across all tables.
//
// Purging rows that are already soft-deleted is bookkeeping and records no
// resource change. A purge can, however, cascade onto Tools that are still
// live, because Tools reference their connection and namespace with ON DELETE
// CASCADE. Those Tools are soft-deleted first in the same transaction, which
// records their Deleted change, so no live resource disappears without one.
func (s *service) PurgeSoftDeletedRecords(ctx context.Context, olderThan time.Time) (int64, error) {
	var totalDeleted int64

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		if err := s.retireToolsOrphanedByPurge(ctx, changes, olderThan); err != nil {
			return err
		}

		for _, table := range tablesToPurge {
			query, args, err := s.sq.
				Delete(table).
				Where(sq.NotEq{"deleted_at": nil}).
				Where(sq.Lt{"deleted_at": olderThan}).
				ToSql()
			if err != nil {
				return err
			}

			result, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return err
			}

			rowsAffected, err := result.RowsAffected()
			if err != nil {
				return err
			}

			totalDeleted += rowsAffected
		}

		return nil
	})

	return totalDeleted, err
}

// retireToolsOrphanedByPurge soft-deletes every live Tool whose connection or
// namespace PurgeSoftDeletedRecords is about to hard-delete, recording a Deleted
// change for each through changes. Tools already soft-deleted recorded their
// deletion when it happened, so they are left for the cascade.
func (s *service) retireToolsOrphanedByPurge(
	ctx context.Context,
	changes *resourceChangeRecorder,
	olderThan time.Time,
) error {
	// The rows the purge removes from each parent table. Placeholders stay
	// relative until the outer statement numbers every parameter.
	purgedConnections := s.sq.
		Select("id").
		From(ConnectionsTable).
		Where(sq.NotEq{"deleted_at": nil}).
		Where(sq.Lt{"deleted_at": olderThan}).
		PlaceholderFormat(sq.Question)
	purgedNamespaces := s.sq.
		Select("path").
		From(NamespacesTable).
		Where(sq.NotEq{"deleted_at": nil}).
		Where(sq.Lt{"deleted_at": olderThan}).
		PlaceholderFormat(sq.Question)

	now := apctx.GetClock(ctx).Now()
	_, err := changes.updateAndRecordEach(
		s.sq.
			Update(ToolsTable).
			Set("deleted_at", now).
			Set("updated_at", now).
			Where(sq.Eq{"deleted_at": nil}).
			Where(sq.Or{
				sq.Expr("connection_id IN (?)", purgedConnections),
				sq.Expr("namespace IN (?)", purgedNamespaces),
			}),
		ResourceChangeKindTool,
		ResourceChangeAspectDeleted,
	)
	return err
}
