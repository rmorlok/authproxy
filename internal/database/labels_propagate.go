package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	"golang.org/x/time/rate"
)

// Carry-forward propagation
// =========================
//
// When a parent's user labels change, the materialized apxy/ portion of
// every descendant resource needs to be re-derived. This file contains the
// helpers that do that work.
//
// All public entry points (RefreshNamespaceLabelsCarryForward,
// RefreshNamespaceLabelsCarryForwardLevel, RefreshConnectionsForConnector)
// drive the walk WITHOUT holding a
// long-running transaction — each row's update runs in its own short
// transaction so concurrent reads are not blocked. Some intermediate state
// drift between rows during a propagation pass is acceptable; the daily
// consistency checker (see issue #198) is the safety net.
//
// These methods are intended to be invoked from background work rather than
// from synchronous API calls — a label change on a deeply nested namespace can
// fan out to a large number of descendants and a foreground propagation would
// block the originating request for too long. In production the namespace and
// connector label subscribers in core call them for changes the relay reads
// from the resource change outbox. Every recompute that corrects a connection,
// connector or namespace records a labels change of its own, which is how the
// propagation reaches resources further down.

// RefreshNamespaceLabelsCarryForward re-derives the materialized apxy/
// portion of every resource that inherits from nsPath, then walks each
// direct child namespace, recomputes its own labels, and recurses. Each
// row's update runs in its own short transaction.
//
// nsPath itself is NOT touched — the caller is responsible for having
// already written the new user labels on that row.
//
// The subscribers use RefreshNamespaceLabelsCarryForwardLevel instead; this
// full walk serves callers that need the whole subtree refreshed at once. The
// changes it records still reach the subscribers, which then find little left
// to correct.
func (s *service) RefreshNamespaceLabelsCarryForward(
	ctx context.Context,
	nsPath string,
) error {
	childPaths, err := s.refreshNamespaceLevel(ctx, nsPath)
	if err != nil {
		return err
	}
	for _, childPath := range childPaths {
		if err := s.RefreshNamespaceLabelsCarryForward(ctx, childPath); err != nil {
			return err
		}
	}
	return nil
}

// RefreshNamespaceLabelsCarryForwardLevel re-derives the materialized apxy/
// portion of every resource directly in nsPath and recomputes each direct child
// namespace's labels, without descending further. Each row's update runs in its
// own short transaction.
//
// A child namespace whose labels change records a namespace labels change, and
// the namespace label subscriber handles that change by calling this method for
// the child. The walk therefore continues one level per subscriber task, and a
// level that fails is retried without repeating the levels above it. A child
// whose labels were already correct records nothing, so its subtree is left to
// the daily consistency check.
func (s *service) RefreshNamespaceLabelsCarryForwardLevel(ctx context.Context, nsPath string) error {
	_, err := s.refreshNamespaceLevel(ctx, nsPath)
	return err
}

// refreshNamespaceLevel refreshes every resource directly in nsPath, then
// recomputes each direct child namespace's labels. It returns the child paths
// so a caller can continue the walk.
func (s *service) refreshNamespaceLevel(ctx context.Context, nsPath string) ([]string, error) {
	if err := s.refreshConnectionsInNamespace(ctx, nsPath); err != nil {
		return nil, err
	}
	if err := s.refreshActorsInNamespace(ctx, nsPath); err != nil {
		return nil, err
	}
	if err := s.refreshEncryptionKeysInNamespace(ctx, nsPath); err != nil {
		return nil, err
	}
	if err := s.refreshConnectorsInNamespace(ctx, nsPath); err != nil {
		return nil, err
	}
	if err := s.refreshRateLimitsInNamespace(ctx, nsPath); err != nil {
		return nil, err
	}
	if err := s.refreshToolSetsInNamespace(ctx, nsPath); err != nil {
		return nil, err
	}
	if err := s.refreshToolsInNamespace(ctx, nsPath); err != nil {
		return nil, err
	}

	childPaths, err := s.directChildNamespacePaths(ctx, nsPath)
	if err != nil {
		return nil, err
	}
	for _, childPath := range childPaths {
		if _, err := s.recomputeNamespaceLabelsTx(ctx, childPath); err != nil {
			return nil, err
		}
	}
	return childPaths, nil
}

// RefreshConnectionsForConnector re-derives the materialized apxy/
// portion of every connection pointing at the logical connector. Labels are
// connector-owned, so a change applies across every generation.
func (s *service) RefreshConnectionsForConnector(ctx context.Context, id apid.ID) error {
	rows, err := s.sq.
		Select("id").
		From(ConnectionsTable).
		Where(sq.Eq{
			"connector_id": id,
			"deleted_at":   nil,
		}).
		RunWith(s.db).
		Query()
	if err != nil {
		return err
	}
	var ids []apid.ID
	for rows.Next() {
		var connID apid.ID
		if err := rows.Scan(&connID); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, connID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, connID := range ids {
		if _, err := s.recomputeConnectionLabelsTx(ctx, connID); err != nil {
			return err
		}
		// Tool projections can drift even when the connection is already correct.
		if err := s.refreshToolsForConnection(ctx, connID); err != nil {
			return err
		}
	}
	return nil
}

// directChildNamespacePaths returns the paths of all immediate (depth+1)
// non-deleted child namespaces of nsPath.
func (s *service) directChildNamespacePaths(ctx context.Context, nsPath string) ([]string, error) {
	depth := namespace.DepthOfPath(nsPath) + 1
	rows, err := s.sq.
		Select("path").
		From(NamespacesTable).
		Where(sq.And{
			sq.Like{"path": nsPath + namespace.PathSeparator + "%"},
			sq.Eq{"depth": depth, "deleted_at": nil},
		}).
		RunWith(s.db).
		Query()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// scanIdsByNamespace returns the ids of every non-deleted row whose
// namespace column equals nsPath. Read-only — runs against s.db.
func (s *service) scanIdsByNamespace(table, nsPath string) ([]apid.ID, error) {
	rows, err := s.sq.
		Select("id").
		From(table).
		Where(sq.Eq{"namespace": nsPath, "deleted_at": nil}).
		RunWith(s.db).
		Query()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []apid.ID
	for rows.Next() {
		var id apid.ID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *service) refreshConnectionsInNamespace(ctx context.Context, nsPath string) error {
	ids, err := s.scanIdsByNamespace(ConnectionsTable, nsPath)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.recomputeConnectionLabelsTx(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *service) refreshActorsInNamespace(ctx context.Context, nsPath string) error {
	ids, err := s.scanIdsByNamespace(ActorTable, nsPath)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.recomputeActorLabelsTx(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *service) refreshEncryptionKeysInNamespace(ctx context.Context, nsPath string) error {
	ids, err := s.scanIdsByNamespace(KeysTable, nsPath)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.recomputeEncryptionKeyLabelsTx(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *service) refreshRateLimitsInNamespace(ctx context.Context, nsPath string) error {
	ids, err := s.scanIdsByNamespace(RateLimitsTable, nsPath)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.recomputeRateLimitLabelsTx(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *service) refreshConnectorsInNamespace(ctx context.Context, nsPath string) error {
	ids, err := s.scanIdsByNamespace(ConnectorsTable, nsPath)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.recomputeConnectorLabelsTx(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// refreshToolSetsInNamespace refreshes each live ToolSet in the exact namespace.
// Per-row transactions preserve the existing propagation consistency model.
func (s *service) refreshToolSetsInNamespace(ctx context.Context, nsPath string) error {
	ids, err := s.scanIdsByNamespace(ToolSetsTable, nsPath)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.recomputeToolSetLabelsTx(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// refreshToolsInNamespace repairs Tools after their namespace's connections have
// been refreshed. Each Tool is re-read and updated in its own short transaction.
func (s *service) refreshToolsInNamespace(ctx context.Context, nsPath string) error {
	ids, err := s.scanIdsByNamespace(ToolsTable, nsPath)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.recomputeToolLabelsTx(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// refreshToolsForConnection repairs descendants of one refreshed connection.
// Re-reading each Tool under its write lock makes concurrent retargeting safe.
func (s *service) refreshToolsForConnection(
	ctx context.Context,
	connectionID apid.ID,
) error {
	rows, err := s.sq.
		Select("id").
		From(ToolsTable).
		Where(sq.Eq{
			"connection_id": connectionID,
			"deleted_at":    nil,
		}).
		RunWith(s.db).
		QueryContext(ctx)
	if err != nil {
		return err
	}

	var ids []apid.ID
	for rows.Next() {
		var id apid.ID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}

	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	for _, id := range ids {
		if _, err := s.recomputeToolLabelsTx(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// recomputeConnectionLabelsTx opens a short transaction, re-derives the
// connection's full labels from its current connector generation + namespace +
// own user labels, and persists the result if it differs. Returns true if
// drift was detected and corrected.
func (s *service) recomputeConnectionLabelsTx(ctx context.Context, id apid.ID) (bool, error) {
	var corrected bool
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var conn Connection
		err := s.sq.
			Select(conn.cols()...).
			From(ConnectionsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			// Lock the row so a concurrent label write can't change it between
			// this read and the comparison that decides whether to record.
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).
			QueryRow().
			Scan(conn.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}

		userLabels, _ := SplitUserAndApxyLabels(conn.Labels)

		cvLabels, err := s.fetchLabelsForCarryForward(ctx, tx, ConnectorsTable, sq.Eq{
			"id":         conn.ConnectorId,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}
		nsLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
			"path":       conn.Namespace,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}

		newLabels := ApplyParentCarryForward(
			userLabels,
			ParentCarryForward{Rt: ApidPrefixToLabelToken(apid.PrefixConnector), Labels: cvLabels},
			ParentCarryForward{Rt: NamespaceLabelToken, Labels: nsLabels},
		)
		newLabels = InjectSelfImplicitLabels(conn.Id, conn.Name, conn.Namespace, newLabels)

		// A corrected row is how namespace and connector relabels, and the
		// daily reconciler, change a connection's effective labels.
		var werr error
		corrected, werr = s.writeRecomputedLabels(
			ctx,
			changes,
			ConnectionsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			ResourceChangeKindConnection,
			conn.Id,
			conn.Namespace,
			conn.Labels,
			newLabels,
		)
		return werr
	})
	return corrected, err
}

// recomputeActorLabelsTx opens a short transaction and re-derives an
// actor's full labels from its namespace and own user labels. Returns true
// if drift was detected and corrected.
func (s *service) recomputeActorLabelsTx(
	ctx context.Context,
	id apid.ID,
) (bool, error) {
	var corrected bool
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var a Actor
		err := s.sq.
			Select(a.cols()...).
			From(ActorTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			// Lock the row so a concurrent label write can't change it between
			// this read and the comparison that decides whether to record.
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).
			QueryRow().
			Scan(a.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}

		userLabels, _ := SplitUserAndApxyLabels(a.Labels)
		nsLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
			"path":       a.Namespace,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}

		newLabels := ApplyParentCarryForward(
			userLabels,
			ParentCarryForward{Rt: NamespaceLabelToken, Labels: nsLabels},
		)
		newLabels = InjectSelfImplicitLabels(a.Id, a.Name, a.Namespace, newLabels)

		var werr error
		corrected, werr = s.writeRecomputedLabels(
			ctx,
			changes,
			ActorTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			}, ResourceChangeKindActor,
			a.Id,
			a.Namespace,
			a.Labels,
			newLabels,
		)
		return werr
	})
	return corrected, err
}

// recomputeEncryptionKeyLabelsTx opens a short transaction and re-derives
// an encryption key's full labels from its namespace and own user labels.
// Returns true if drift was detected and corrected.
func (s *service) recomputeEncryptionKeyLabelsTx(
	ctx context.Context,
	id apid.ID,
) (bool, error) {
	var corrected bool
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var ek Key
		err := s.sq.
			Select(ek.cols()...).
			From(KeysTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			// Lock the row so a concurrent label write can't change it between
			// this read and the comparison that decides whether to record.
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).
			QueryRow().
			Scan(ek.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}

		userLabels, _ := SplitUserAndApxyLabels(ek.Labels)
		nsLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
			"path":       ek.Namespace,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}

		newLabels := ApplyParentCarryForward(
			userLabels,
			ParentCarryForward{Rt: NamespaceLabelToken, Labels: nsLabels},
		)
		newLabels = InjectSelfImplicitLabels(ek.Id, ek.Name, ek.Namespace, newLabels)

		var werr error
		corrected, werr = s.writeRecomputedLabels(
			ctx,
			changes,
			KeysTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			ResourceChangeKindKey,
			ek.Id,
			ek.Namespace,
			ek.Labels,
			newLabels,
		)
		return werr
	})
	return corrected, err
}

// recomputeRateLimitLabelsTx opens a short transaction and re-derives a
// rate limit's full labels from its namespace and own user labels. Returns
// true if drift was detected and corrected.
func (s *service) recomputeRateLimitLabelsTx(
	ctx context.Context,
	id apid.ID,
) (bool, error) {
	var corrected bool
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var rl RateLimit
		err := s.sq.
			Select(rl.cols()...).
			From(RateLimitsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			// Lock the row so a concurrent label write can't change it between
			// this read and the comparison that decides whether to record.
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).
			QueryRow().
			Scan(rl.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}

		userLabels, _ := SplitUserAndApxyLabels(rl.Labels)
		nsLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
			"path":       rl.Namespace,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}

		newLabels := ApplyParentCarryForward(
			userLabels,
			ParentCarryForward{Rt: NamespaceLabelToken, Labels: nsLabels},
		)
		newLabels = InjectSelfImplicitLabels(rl.Id, rl.Name, rl.Namespace, newLabels)

		var werr error
		corrected, werr = s.writeRecomputedLabels(
			ctx,
			changes,
			RateLimitsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			ResourceChangeKindRateLimit,
			rl.Id,
			rl.Namespace,
			rl.Labels,
			newLabels,
		)
		return werr
	})
	return corrected, err
}

// recomputeConnectorLabelsTx opens a short transaction and
// re-derives a connector's full labels from its namespace and own
// user labels. Returns true if drift was detected and corrected.
func (s *service) recomputeConnectorLabelsTx(ctx context.Context, id apid.ID) (bool, error) {
	var corrected bool
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var connector Connector
		err := s.sq.
			Select(connector.cols()...).
			From(ConnectorsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			// Lock the row so a concurrent label write can't change it between
			// this read and the comparison that decides whether to record.
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).
			QueryRow().
			Scan(connector.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}

		userLabels, _ := SplitUserAndApxyLabels(connector.Labels)
		nsLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
			"path":       connector.Namespace,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}

		newLabels := ApplyParentCarryForward(
			userLabels,
			ParentCarryForward{Rt: NamespaceLabelToken, Labels: nsLabels},
		)
		newLabels = InjectSelfImplicitLabels(
			connector.Id,
			connector.Name,
			connector.Namespace,
			newLabels,
		)

		// Connections carry the connector's labels forward, so a namespace
		// relabel or the daily reconciler correcting a connector reaches them
		// through the labels change this records.
		var werr error
		corrected, werr = s.writeRecomputedLabels(
			ctx,
			changes,
			ConnectorsTable,
			sq.Eq{"id": id, "deleted_at": nil},
			ResourceChangeKindConnector,
			connector.Id,
			connector.Namespace,
			connector.Labels,
			newLabels,
		)
		return werr
	})
	return corrected, err
}

// recomputeToolSetLabelsTx re-derives namespace and self labels in a short
// transaction. Only drifted labels and updated_at are written; selector state
// and its revision remain unchanged. Concurrent deletion is a harmless no-op.
func (s *service) recomputeToolSetLabelsTx(ctx context.Context, id apid.ID) (bool, error) {
	var corrected bool
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		toolSet, err := s.getToolSet(ctx, tx, sq.Eq{"id": id})
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}

		userLabels, _ := SplitUserAndApxyLabels(toolSet.Labels)

		nsLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
			"path": toolSet.Namespace, "deleted_at": nil,
		})
		if err != nil {
			return err
		}

		newLabels := ApplyParentCarryForward(
			userLabels,
			ParentCarryForward{
				Rt:     NamespaceLabelToken,
				Labels: nsLabels,
			},
		)
		newLabels = InjectSelfImplicitLabels(
			toolSet.Id,
			toolSet.Name,
			toolSet.Namespace,
			newLabels,
		)

		corrected, err = s.writeRecomputedLabels(
			ctx,
			changes,
			ToolSetsTable,
			sq.Eq{"id": id, "deleted_at": nil},
			ResourceChangeKindToolSet,
			toolSet.Id,
			toolSet.Namespace,
			toolSet.Labels,
			newLabels,
		)
		return err
	})
	if err != nil {
		return false, err
	}

	return corrected, nil
}

// recomputeToolLabelsTx rebuilds projections from the Tool's current binding and
// authored labels. Locking before reading prevents a sweep from restoring stale
// labels after a rename, retarget, or metadata edit. Parent label changes remain
// eventually consistent. Only labels and updated_at change; definitions, active
// revisions, and annotations are untouched. A deleted Tool/namespace is skipped.
func (s *service) recomputeToolLabelsTx(
	ctx context.Context,
	id apid.ID,
) (bool, error) {
	var corrected bool
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		if err := s.lockToolForWrite(ctx, tx, id); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}

		tool, err := s.getTool(ctx, tx, id)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}

		previous := tool.Labels
		if err := s.populateToolLabels(
			ctx,
			tx,
			tool,
			false, // requireLiveConnection
		); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}

		corrected, err = s.writeRecomputedLabels(
			ctx,
			changes,
			ToolsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			ResourceChangeKindTool,
			tool.Id,
			tool.Namespace,
			previous,
			tool.Labels,
		)
		return err
	})
	if err != nil {
		return false, err
	}

	return corrected, nil
}

// recomputeNamespaceLabelsTx opens a short transaction and re-derives a
// namespace's full labels from its immediate parent and its own user labels.
// Returns true if drift was detected and corrected, in which case a namespace
// labels change is recorded in the same transaction.
func (s *service) recomputeNamespaceLabelsTx(ctx context.Context, path string) (bool, error) {
	var corrected bool
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var ns Namespace
		err := s.sq.
			Select(ns.cols()...).
			From(NamespacesTable).
			Where(sq.Eq{"path": path, "deleted_at": nil}).
			// Lock the row so a concurrent label write can't change it between
			// this read and the comparison that decides whether to record.
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).
			QueryRow().
			Scan(ns.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}

		userLabels, _ := SplitUserAndApxyLabels(ns.Labels)

		prefixes := namespace.SplitPathToPrefixes(ns.Path)
		var parentLabels Labels
		if len(prefixes) > 1 {
			parentLabels, err = s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
				"path":       prefixes[len(prefixes)-2],
				"deleted_at": nil,
			})
			if err != nil {
				return err
			}
		}

		newLabels := ApplyParentCarryForward(
			userLabels,
			ParentCarryForward{Rt: NamespaceLabelToken, Labels: parentLabels},
		)
		newLabels = InjectNamespaceSelfImplicitLabels(ns.Path, newLabels)

		// The namespace's own descendants inherit the corrected labels, so the
		// labels change this records continues the propagation one level
		// further down.
		var werr error
		corrected, werr = s.writeRecomputedLabels(
			ctx,
			changes,
			NamespacesTable,
			sq.Eq{
				"path":       path,
				"deleted_at": nil,
			},
			ResourceChangeKindNamespace,
			apid.Nil,
			ns.Path,
			ns.Labels,
			newLabels,
		)
		return werr
	})
	return corrected, err
}

// writeRecomputedLabels persists a recomputed labels map to a row when it
// differs from the row's current labels, and records a labels change for the
// row's resource (kind, id and namespace) in the same transaction. Returns true
// if a row was actually updated (drift was detected and corrected). Used by
// both the propagation subscribers (which expect drift after a parent change)
// and the daily reconciler (which mostly finds none), so every carry-forward
// correction reaches the outbox the same way.
func (s *service) writeRecomputedLabels(
	ctx context.Context,
	changes *resourceChangeRecorder,
	table string,
	where sq.Eq,
	kind ResourceChangeKind,
	id apid.ID,
	namespace string,
	current, newLabels Labels,
) (bool, error) {
	if labelsEqual(current, newLabels) {
		return false, nil
	}
	_, err := s.sq.
		Update(table).
		Set("labels", newLabels).
		Set("updated_at", apctx.GetClock(ctx).Now()).
		Where(where).
		RunWith(changes.tx).
		ExecContext(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to write recomputed labels in %s: %w", table, err)
	}

	return true, changes.recordChange(kind, id, namespace, ResourceChangeAspectLabels)
}

// labelsEqual reports whether two label maps contain exactly the same
// key/value pairs. nil and empty are treated as equal.
func labelsEqual(a, b Labels) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// ReconcilePosition is the carry-forward labels sweep's task checkpoint payload: the
// point after which the sweep continues. It is stored as JSON, so its field names
// must stay compatible across releases.
type ReconcilePosition struct {
	// Step names the reconcileStep to continue.
	Step string `json:"step"`
	// AfterKey is the last key finished within Step, or empty when no key in the
	// step has been finished yet.
	AfterKey string `json:"afterKey"`
}

// ReconcileCheckpointer saves and resumes the carry-forward labels sweep. It is a
// named alias because the DB interface's mock generator cannot parse generic types.
type ReconcileCheckpointer = TaskCheckpointer[ReconcilePosition]

// reconcileStep is one table walked by the carry-forward labels sweep.
type reconcileStep struct {
	// name identifies the step in logs and in the persisted checkpoint, so it must
	// stay stable across releases.
	name string
	// table is the known table to walk.
	table string
	// keyColumn is the table's unique, immutable key. Label writes never change it,
	// which keeps the walk's position valid while it updates rows.
	keyColumn string
	// recompute repairs the row with the given key, reporting whether it had drifted.
	recompute func(ctx context.Context, key string) (bool, error)
}

// byID adapts an ID-keyed recompute function to the string keys of reconcileStep.
func byID(recompute func(context.Context, apid.ID) (bool, error)) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, key string) (bool, error) {
		return recompute(ctx, apid.ID(key))
	}
}

// reconcileSteps lists the sweep's walks in order: top-down, so child resources
// see parent labels repaired earlier in the same pass. Append new steps at a
// position that preserves this, keeping the names of existing steps.
func (s *service) reconcileSteps() []reconcileStep {
	return []reconcileStep{
		// Namespace paths sort each parent before its children, so a single pass
		// repairs a whole subtree.
		{name: "namespaces", table: NamespacesTable, keyColumn: "path", recompute: s.recomputeNamespaceLabelsTx},
		{name: "connectors", table: ConnectorsTable, keyColumn: "id", recompute: byID(s.recomputeConnectorLabelsTx)},
		{name: "connections", table: ConnectionsTable, keyColumn: "id", recompute: byID(s.recomputeConnectionLabelsTx)},
		{name: "actors", table: ActorTable, keyColumn: "id", recompute: byID(s.recomputeActorLabelsTx)},
		{name: "keys", table: KeysTable, keyColumn: "id", recompute: byID(s.recomputeEncryptionKeyLabelsTx)},
		{name: "rate_limits", table: RateLimitsTable, keyColumn: "id", recompute: byID(s.recomputeRateLimitLabelsTx)},
		{name: "tool_sets", table: ToolSetsTable, keyColumn: "id", recompute: byID(s.recomputeToolSetLabelsTx)},
		// Tools follow their parent connections, and this step also initializes
		// labels on rows created before metadata storage was introduced.
		{name: "tools", table: ToolsTable, keyColumn: "id", recompute: byID(s.recomputeToolLabelsTx)},
	}
}

// ReconcileCarryForwardLabels walks every labelled resource type in
// batches and re-derives the materialized apxy/ portion of each row. Each
// row's update runs in its own short transaction; matching labels and modification
// timestamps remain unchanged.
//
// Progress is saved through checkpointer after each full batch and each finished
// step. A sweep is finished only when its last step completes: until then, every
// call continues from the checkpoint, so a retry, a restarted worker, or the next
// scheduled run repeats at most one batch and a sweep too large for one run still
// reaches every table. Returns the number of rows corrected by this call, not the
// sweep as a whole, including when it returns an error.
//
// Overlapping calls are safe: rows are repaired idempotently, and when one call
// saves progress the others get an error wrapping ErrTaskCheckpointConflict at
// their next save and stop, leaving the sweep to the call that won.
//
// batchSize controls the page size for each key query. limiter, when
// non-nil, is consulted before processing each row — providing a per-row
// records/sec rate limit so a daily sweep over a large fleet is bounded
// even though page reads are cheap. A nil limiter means unlimited.
func (s *service) ReconcileCarryForwardLabels(
	ctx context.Context,
	checkpointer *ReconcileCheckpointer,
	batchSize int32,
	limiter *rate.Limiter,
) (int64, error) {
	if batchSize <= 0 {
		batchSize = 100
	}

	steps := s.reconcileSteps()
	firstStep, afterKey, err := s.reconcileResumePoint(ctx, checkpointer, steps)
	if err != nil {
		return 0, fmt.Errorf("load reconcile checkpoint: %w", err)
	}

	s.logger.Info(
		"starting carry-forward labels reconciliation",
		"batch_size", batchSize,
		"rate_limit", rateLimitLogValue(limiter),
		"step", steps[firstStep].name,
		"after_key", afterKey,
	)

	var totalCorrected int64

	for i := firstStep; i < len(steps); i++ {
		step := steps[i]
		saveProgress := func(lastKey string) error {
			return checkpointer.Save(ctx, ReconcilePosition{Step: step.name, AfterKey: lastKey})
		}

		corrected, err := s.reconcileLabelsByKey(ctx, step, afterKey, batchSize, limiter, saveProgress)
		totalCorrected += corrected
		if err != nil {
			s.logger.Error(
				"carry-forward labels reconciliation failed",
				"step", step.name,
				"corrected_so_far", totalCorrected,
				"error", err,
			)
			return totalCorrected, fmt.Errorf("reconcile %s: %w", step.name, err)
		}
		s.logger.Info(
			"reconciled resource type",
			"step", step.name,
			"corrected", corrected,
		)

		afterKey = ""
		if i+1 < len(steps) {
			if err := checkpointer.Save(ctx, ReconcilePosition{Step: steps[i+1].name}); err != nil {
				return totalCorrected, fmt.Errorf("save reconcile checkpoint: %w", err)
			}
		}
	}

	if err := checkpointer.Clear(ctx); err != nil {
		return totalCorrected, fmt.Errorf("clear reconcile checkpoint: %w", err)
	}

	s.logger.Info("carry-forward labels reconciliation complete", "total_corrected", totalCorrected)
	return totalCorrected, nil
}

// reconcileResumePoint returns the index of the step to run first and the key
// after which to continue it. With no checkpoint the sweep starts from the top, as
// it does for a checkpoint this release cannot use: one naming a step it no longer
// has, or one it cannot decode. The checkpointer keeps that checkpoint's revision,
// so the sweep's first save replaces it.
func (s *service) reconcileResumePoint(
	ctx context.Context,
	checkpointer *ReconcileCheckpointer,
	steps []reconcileStep,
) (int, string, error) {
	position, err := checkpointer.Load(ctx)
	if errors.Is(err, ErrInvalidTaskCheckpointPayload) {
		s.logger.Warn("ignoring unreadable reconcile checkpoint", "error", err)
		return 0, "", nil
	}
	if err != nil || position == nil {
		return 0, "", err
	}

	for i, step := range steps {
		if step.name == position.Step {
			return i, position.AfterKey, nil
		}
	}

	s.logger.Warn("ignoring reconcile checkpoint for unknown step", "step", position.Step)
	return 0, "", nil
}

func rateLimitLogValue(limiter *rate.Limiter) string {
	if limiter == nil {
		return "unlimited"
	}
	return fmt.Sprintf("%v rps", limiter.Limit())
}

// reconcileLabelsByKey walks a step's live keys in bounded ascending pages,
// starting after afterKey (empty starts at the beginning). Paging by key instead
// of by offset keeps writes from moving the walk's position: PostgreSQL stores an
// updated row at a new physical location, so an unordered offset walk that repairs
// rows skips and repeats others. The caller supplies a positive batchSize; limiting
// applies per row. saveProgress runs after each full page with its last key.
// Returns the number of rows corrected, including when it returns an error.
func (s *service) reconcileLabelsByKey(
	ctx context.Context,
	step reconcileStep,
	afterKey string,
	batchSize int32,
	limiter *rate.Limiter,
	saveProgress func(lastKey string) error,
) (int64, error) {
	var corrected int64
	lastKey := afterKey
	for {
		query := s.sq.
			Select(step.keyColumn).
			From(step.table).
			Where(sq.Eq{"deleted_at": nil}).
			OrderBy(step.keyColumn).
			Limit(uint64(batchSize))
		if lastKey != "" {
			query = query.Where(sq.Gt{step.keyColumn: lastKey})
		}

		rows, err := query.
			RunWith(s.db).
			QueryContext(ctx)
		if err != nil {
			return corrected, err
		}

		keys := make([]string, 0, batchSize)
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return corrected, err
			}

			keys = append(keys, key)
		}

		// Release the read cursor before opening any per-row write transaction.
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return corrected, err
		}

		for _, key := range keys {
			if limiter != nil {
				if err := limiter.Wait(ctx); err != nil {
					return corrected, err
				}
			}

			wasCorrected, err := step.recompute(ctx, key)
			if err != nil {
				return corrected, err
			}

			if wasCorrected {
				corrected++
				s.logger.Info("reconciled drifted carry-forward labels", "type", step.name, "key", key)
			}
		}

		if len(keys) < int(batchSize) {
			return corrected, nil
		}

		lastKey = keys[len(keys)-1]
		if err := saveProgress(lastKey); err != nil {
			return corrected, fmt.Errorf("save reconcile checkpoint: %w", err)
		}
	}
}
