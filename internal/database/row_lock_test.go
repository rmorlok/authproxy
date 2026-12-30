package database

import (
	"database/sql"
	"testing"

	sq "github.com/Masterminds/squirrel"
	"github.com/mattn/go-sqlite3"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/stretchr/testify/require"
)

// TestLockRow verifies that locking returns only the requested row and leaves
// its metadata and the resource change outbox untouched, even after commit.
func TestLockRow(t *testing.T) {
	ctx := t.Context()
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)
	before, err := db.GetNamespace(ctx, "root")
	require.NoError(t, err)
	tx, err := raw.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()

	// Read the entire namespace using its path as the key.
	var locked Namespace
	where := sq.Eq{"path": "root", "deleted_at": nil}
	row := s.lockRow(ctx, tx, NamespacesTable, where, rowLockForNoKeyUpdate, locked.cols()...)
	require.NoError(t, row.Scan(locked.fields()...))
	require.Equal(t, before, &locked)

	// Callers can distinguish a missing parent from a database error.
	missing := s.lockRow(ctx, tx, NamespacesTable, sq.Eq{"path": "root.missing"}, rowLockForUpdate, "path")
	require.ErrorIs(t, missing.Scan(&locked.Path), sql.ErrNoRows)
	require.NoError(t, tx.Commit())

	// SQLite's lock acquisition writes the row without changing its contents.
	after, err := db.GetNamespace(ctx, "root")
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Empty(t, drainChanges(t, ctx, s, ResourceChangeKindNamespace))
}

// TestLockRowContention probes the lock from a second transaction after Scan.
// Nonblocking queries distinguish lock strengths without timing a blocked writer.
func TestLockRowContention(t *testing.T) {
	_, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	s := db.(*service)
	raw.SetMaxOpenConns(2)
	where := sq.Eq{"path": "root"}
	for _, test := range []struct {
		mode        rowLockMode
		compatible  string
		conflicting string
	}{
		{rowLockForShare, "FOR SHARE", "FOR NO KEY UPDATE"},
		{rowLockForNoKeyUpdate, "FOR KEY SHARE", "FOR SHARE"},
		{rowLockForUpdate, "", "FOR KEY SHARE"},
	} {
		t.Run(string(test.mode), func(t *testing.T) {
			ctx := t.Context()
			holder, err := raw.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer holder.Rollback()
			var path string
			require.NoError(t, s.lockRow(ctx, holder, NamespacesTable, where, test.mode, "path").Scan(&path))

			other, err := raw.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer other.Rollback()
			if s.cfg.GetProvider() == config.DatabaseProviderSqlite {
				// Every mode reserves SQLite's writer before returning the row.
				_, err = other.ExecContext(ctx, "PRAGMA busy_timeout = 0")
				require.NoError(t, err)
				_, err = s.sq.Update(NamespacesTable).
					Set("state", NamespaceStateActive).
					Where(where).
					RunWith(other).ExecContext(ctx)
				var busy sqlite3.Error
				require.ErrorAs(t, err, &busy)
				require.Equal(t, sqlite3.ErrBusy, busy.Code)
				return
			}

			// On PostgreSQL, request the strongest compatible lock first.
			probe := s.sq.Select("path").From(NamespacesTable).Where(where).RunWith(other)
			if test.compatible != "" {
				require.NoError(t, probe.Suffix(test.compatible+" NOWAIT").QueryRowContext(ctx).Scan(&path))
			}
			err = probe.Suffix(test.conflicting + " NOWAIT").QueryRowContext(ctx).Scan(&path)
			var blocked interface{ SQLState() string }
			require.ErrorAs(t, err, &blocked)
			require.Equal(t, "55P03", blocked.SQLState())
		})
	}
}

// actorLockProbe checks for a competing writer while UpsertActor compares the
// stored row with the authenticated caller, before it can issue a real update.
type actorLockProbe struct {
	IActorData
	probe func()
}

// GetLabels runs the probe once, even if the update reads the labels again.
func (p *actorLockProbe) GetLabels() map[string]string {
	if p.probe != nil {
		p.probe()
		p.probe = nil
	}
	return p.IActorData.GetLabels()
}

// TestUpsertActorReservesSqliteWriter checks that a worker cannot take the
// SQLite write lock between an authenticated request's actor read and update.
func TestUpsertActorReservesSqliteWriter(t *testing.T) {
	ctx := t.Context()
	cfg, db, raw := MustApplyBlankTestDbConfigRaw(t, nil)
	if cfg.GetRoot().Database.GetProvider() != config.DatabaseProviderSqlite {
		t.Skip("PostgreSQL locks the actor row independently of other writers")
	}

	// Authenticate the caller once, then change a label on the next request.
	data := &Actor{Namespace: "root", ExternalId: "poller"}
	first, err := db.UpsertActor(ctx, data)
	require.NoError(t, err)
	data.Labels = Labels{"team": "blue"}

	// Try an unrelated write from another connection without waiting. A plain
	// SELECT would allow it and leave the actor update with a stale snapshot.
	raw.SetMaxOpenConns(2)
	other, err := raw.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer other.Rollback()
	_, err = other.ExecContext(ctx, "PRAGMA busy_timeout = 0")
	require.NoError(t, err)
	probe := &actorLockProbe{IActorData: data, probe: func() {
		_, err := other.ExecContext(ctx, "UPDATE namespaces SET updated_at = updated_at WHERE path = 'root'")
		var busy sqlite3.Error
		require.ErrorAs(t, err, &busy)
		require.Equal(t, sqlite3.ErrBusy, busy.Code)
	}}

	// The authenticated request can complete its update without a lock upgrade.
	updated, err := db.UpsertActor(ctx, probe)
	require.NoError(t, err)
	require.Nil(t, probe.probe)
	require.Equal(t, first.Id, updated.Id)
	require.Equal(t, "blue", updated.Labels["team"])
}
