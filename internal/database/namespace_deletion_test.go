package database

import (
	"context"
	"errors"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/stretchr/testify/require"
)

// TestBeginNamespaceDeletion verifies that authorization sees the entire
// literal subtree and that retries cannot extend the accepted deadline.
func TestBeginNamespaceDeletion(t *testing.T) {
	f := newConnectionChangeFixture(t)
	now := time.Date(2026, 10, 30, 12, 0, 0, 123456789, time.UTC)
	ctx := apctx.WithFixedClock(f.ctx, now)
	const target = "root.team_A"
	siblings := []string{"root.teamXA", "root.team_a", "root.team_A2"}
	for _, path := range siblings {
		require.NoError(t, f.s.EnsureNamespaceByPath(ctx, path))
	}
	require.NoError(t, f.s.EnsureNamespaceByPath(ctx, target+".hidden.child"))
	require.NoError(t, f.s.EnsureNamespaceByPath(ctx, target+".gone"))
	require.NoError(t, f.s.DeleteNamespace(ctx, target+".gone"))

	// Model pre-existing connections under a path with no namespace row.
	// Multiple resources at the same path must appear once in the scope.
	_, err := f.s.sq.Update(ConnectionsTable).Set("namespace", target+".orphan").
		Where(sq.Eq{"id": []apid.ID{f.conn, f.peer}}).RunWith(f.s.db).ExecContext(ctx)
	require.NoError(t, err)
	f.drain(t)

	// Denying a hidden descendant leaves every row and the outbox unchanged.
	denied := errors.New("insufficient scope")
	live := []string{target, target + ".hidden", target + ".hidden.child"}
	var scope []string
	op, err := f.s.BeginNamespaceDeletion(ctx, target, time.Minute, func(paths []string) error {
		scope = paths
		return denied
	})
	require.ErrorIs(t, err, denied)
	require.Nil(t, op)
	require.Equal(t, append(live, target+".orphan"), scope)
	require.Empty(t, f.drain(t))
	for _, path := range live {
		ns, err := f.s.GetNamespace(ctx, path)
		require.NoError(t, err)
		require.Equal(t, NamespaceStateActive, ns.State)
		require.Nil(t, ns.DeletionID)
	}

	// All live rows get one operation, with database-precision timestamps.
	allow := func([]string) error { return nil }
	op, err = f.s.BeginNamespaceDeletion(ctx, target, time.Minute, allow)
	require.NoError(t, err)
	require.NotEmpty(t, op.ID)
	require.Equal(t, target, op.Root)
	require.Equal(t, now.Truncate(time.Microsecond).Add(time.Minute), op.Deadline)
	for _, path := range live {
		ns, err := f.s.GetNamespace(ctx, path)
		require.NoError(t, err)
		require.Equal(t, NamespaceStateDestroying, ns.State)
		require.Equal(t, &op.ID, ns.DeletionID)
		require.Equal(t, &op.Root, ns.DeletionRoot)
		require.True(t, ns.DeletionDeadline.Equal(op.Deadline))
		require.True(t, ns.UpdatedAt.Equal(now.Truncate(time.Microsecond)))
		require.Nil(t, ns.DeletedAt)
	}
	for _, path := range siblings {
		ns, err := f.s.GetNamespace(ctx, path)
		require.NoError(t, err)
		require.Equal(t, NamespaceStateActive, ns.State)
		require.Nil(t, ns.DeletionID)
	}
	require.Len(t, f.drain(t), len(live))

	// Even after expiry, retries must validate and join the original operation.
	ctx = apctx.WithFixedClock(ctx, now.Add(time.Hour))
	_, err = f.s.BeginNamespaceDeletion(ctx, target, time.Hour, func([]string) error { return denied })
	require.ErrorIs(t, err, denied)
	for _, path := range live {
		joined, err := f.s.BeginNamespaceDeletion(ctx, path, time.Hour, allow)
		require.NoError(t, err)
		require.Equal(t, op.ID, joined.ID)
		require.Equal(t, target, joined.Root)
		require.True(t, op.Deadline.Equal(joined.Deadline))
	}
	require.Empty(t, f.drain(t))
}

// TestBeginNamespaceDeletionProtection rejects invalid requests and never
// treats a legacy destroying row as evidence of an authorized operation.
func TestBeginNamespaceDeletionProtection(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	ctx := apctx.WithFixedClock(context.Background(), changeTestNow)
	allow := func([]string) error { return nil }
	require.NoError(t, db.EnsureNamespaceByPath(ctx, "root.team.legacy"))
	require.NoError(t, db.SetNamespaceState(ctx, "root.team.legacy", NamespaceStateDestroying))
	drainChanges(t, ctx, db.(*service), ResourceChangeKindNamespace)

	// A hidden conflict must not take precedence over an authorization denial.
	denied := errors.New("insufficient scope")
	_, err := db.BeginNamespaceDeletion(ctx, "root.team", time.Minute, func([]string) error { return denied })
	require.ErrorIs(t, err, denied)

	// Protect the root and reject the legacy row directly and through its parent.
	for _, path := range []string{"root", "root.team", "root.team.legacy"} {
		_, err := db.BeginNamespaceDeletion(ctx, path, time.Minute, allow)
		require.ErrorIs(t, err, ErrProtected, path)
	}
	_, err = db.BeginNamespaceDeletion(ctx, "root.missing", time.Minute, allow)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = db.BeginNamespaceDeletion(ctx, "root.team.**", time.Minute, allow)
	require.Error(t, err)
	require.Empty(t, drainChanges(t, ctx, db.(*service), ResourceChangeKindNamespace))

	// Tombstones no longer block new operations or count as live targets.
	require.NoError(t, db.DeleteNamespace(ctx, "root.team.legacy"))
	_, err = db.BeginNamespaceDeletion(ctx, "root.team.legacy", time.Minute, allow)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = db.BeginNamespaceDeletion(ctx, "root.team", time.Minute, nil)
	require.Error(t, err)
	_, err = db.BeginNamespaceDeletion(ctx, "root.team", 0, allow)
	require.Error(t, err)
	id := "fake-operation"
	require.Error(t, db.CreateNamespace(ctx, &Namespace{Path: "root.fake", DeletionID: &id}))
	_, err = db.BeginNamespaceDeletion(ctx, "root.team", time.Minute, allow)
	require.NoError(t, err)
}

// TestBeginNamespaceDeletionStaleOwner covers legacy deletion of an operation
// root while it still owns a descendant. Neither a retry nor a new parent
// request may treat this unreachable operation as a real dependency.
func TestBeginNamespaceDeletionStaleOwner(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	ctx := apctx.WithFixedClock(context.Background(), changeTestNow)
	allow := func([]string) error { return nil }
	const branch = "root.team.branch"
	require.NoError(t, db.EnsureNamespaceByPath(ctx, branch+".child"))
	_, err := db.BeginNamespaceDeletion(ctx, branch, time.Minute, allow)
	require.NoError(t, err)
	require.NoError(t, db.DeleteNamespace(ctx, branch))

	// The root is gone, but the remaining child still needs explicit repair.
	_, err = db.BeginNamespaceDeletion(ctx, branch, time.Minute, allow)
	require.ErrorIs(t, err, ErrNotFound)
	for _, path := range []string{"root.team", branch + ".child"} {
		_, err = db.BeginNamespaceDeletion(ctx, path, time.Minute, allow)
		require.ErrorIs(t, err, ErrProtected)
	}
	parent, err := db.GetNamespace(ctx, "root.team")
	require.NoError(t, err)
	require.Equal(t, NamespaceStateActive, parent.State)
}

// TestBeginNamespaceDeletionRollback fails the outbox insert after the bulk
// update. Neither state nor ownership can commit without its change record.
func TestBeginNamespaceDeletionRollback(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	ctx := apctx.WithFixedClock(context.Background(), changeTestNow)
	require.NoError(t, db.EnsureNamespaceByPath(ctx, "root.team.child"))
	_, err := raw.ExecContext(ctx, "ALTER TABLE resource_changes RENAME TO unavailable")
	require.NoError(t, err)

	_, err = db.BeginNamespaceDeletion(ctx, "root.team", time.Minute, func([]string) error { return nil })
	require.ErrorContains(t, err, "resource_changes")
	for _, path := range []string{"root.team", "root.team.child"} {
		ns, err := db.GetNamespace(ctx, path)
		require.NoError(t, err)
		require.Equal(t, NamespaceStateActive, ns.State)
		require.Nil(t, ns.DeletionID)
		require.Nil(t, ns.DeletionRoot)
		require.Nil(t, ns.DeletionDeadline)
	}
}

// TestBeginNamespaceDeletionWaitsForChild verifies the subtree is read in a
// fresh statement after acquiring the target lock. A combined lock and scan
// on PostgreSQL would miss an uncommitted child in its original snapshot.
func TestBeginNamespaceDeletionWaitsForChild(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)
	raw.SetMaxOpenConns(3)
	ctx, cancel := context.WithTimeout(apctx.WithFixedClock(context.Background(), changeTestNow), 15*time.Second)
	defer cancel()
	require.NoError(t, db.EnsureNamespaceByPath(ctx, "root.team"))

	// A writer holds the target lock and has inserted a still-invisible child.
	writer, err := raw.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer writer.Rollback()
	_, err = writer.ExecContext(ctx, "UPDATE namespaces SET state = state WHERE path = 'root.team'")
	require.NoError(t, err)
	changes := s.resourceChangeRecorderForTx(ctx, writer)
	require.NoError(t, s.createNamespace(ctx, changes, &Namespace{Path: "root.team.child"}))

	// Wait until the delete is contending for the same row or SQLite writer.
	var scope []string
	done := make(chan error, 1)
	go func() {
		_, err := db.BeginNamespaceDeletion(ctx, "root.team", time.Minute, func(paths []string) error {
			scope = paths
			return nil
		})
		done <- err
	}()
	require.Eventually(t, func() bool {
		if s.cfg.GetProvider() == config.DatabaseProviderSqlite {
			return raw.Stats().InUse == 2
		}
		var waiting int
		err := raw.QueryRowContext(ctx,
			"SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'",
		).Scan(&waiting)
		return err == nil && waiting > 0
	}, 3*time.Second, 10*time.Millisecond)

	// The newly committed child must participate in both decisions.
	require.NoError(t, writer.Commit())
	changes.committed()
	require.NoError(t, <-done)
	require.Equal(t, []string{"root.team", "root.team.child"}, scope)
	child, err := db.GetNamespace(ctx, "root.team.child")
	require.NoError(t, err)
	require.Equal(t, NamespaceStateDestroying, child.State)
}

// TestBeginNamespaceDeletionConcurrent races duplicate and overlapping
// requests. Either branch can win, but every path must have one stable owner.
func TestBeginNamespaceDeletionConcurrent(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	raw.SetMaxOpenConns(4)
	ctx, cancel := context.WithTimeout(apctx.WithFixedClock(context.Background(), changeTestNow), 15*time.Second)
	defer cancel()
	const parent, child = "root.team", "root.team.child"
	require.NoError(t, db.EnsureNamespaceByPath(ctx, child+".leaf"))
	drainChanges(t, ctx, db.(*service), ResourceChangeKindNamespace)

	// Release all requests together, using different grace periods to detect
	// a retry accidentally changing the winner's operation.
	type result struct {
		path string
		op   *NamespaceDeletion
		err  error
	}
	start := make(chan struct{})
	requests := []string{parent, child, child, parent}
	results := make(chan result, len(requests))
	for i, path := range requests {
		go func() {
			<-start
			op, err := db.BeginNamespaceDeletion(ctx, path, time.Duration(i+1)*time.Minute, func([]string) error { return nil })
			results <- result{path, op, err}
		}()
	}
	close(start)
	var completed []result
	for range requests {
		completed = append(completed, <-results)
	}

	// The initial response and every retry agree with the persisted metadata.
	for _, res := range completed {
		require.NoError(t, res.err)
		ns, err := db.GetNamespace(ctx, res.path)
		require.NoError(t, err)
		require.Equal(t, ns.DeletionID, &res.op.ID)
		require.Equal(t, ns.DeletionRoot, &res.op.Root)
		require.True(t, ns.DeletionDeadline.Equal(res.op.Deadline))
	}
	require.ElementsMatch(t, []ResourceChangeRecord{
		changeOf(ResourceChangeKindNamespace, apid.Nil, parent, aState),
		changeOf(ResourceChangeKindNamespace, apid.Nil, child, aState),
		changeOf(ResourceChangeKindNamespace, apid.Nil, child+".leaf", aState),
	}, drainChanges(t, ctx, db.(*service), ResourceChangeKindNamespace))
}
