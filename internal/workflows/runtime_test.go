package workflows

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/client"
	_ "github.com/mattn/go-sqlite3"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/migration"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/stretchr/testify/require"
)

// TestMigrateSqliteAndRuntimePing checks that the runtime can query the schema
// created by the application's SQLite migrations.
func TestMigrateSqliteAndRuntimePing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "workflows.sqlite")
	root := &config.Root{
		Database: &config.Database{
			InnerVal: &config.DatabaseSqlite{
				Provider: config.DatabaseProviderSqlite,
				Path:     dbPath,
			},
		},
	}
	logger := slog.New(slog.DiscardHandler)

	// Apply the full SQLite migration chain before opening the runtime.
	require.NoError(t, RunMigrations(
		context.Background(),
		root,
		logger,
		migration.DirectionUp,
		nil,
	))
	status := MigrationStatus(context.Background(), root)
	require.Equal(t, migration.StateCurrent, status.State)
	require.Equal(t, uint(5), status.AvailableVersion)
	require.Equal(t, uint(5), *status.CurrentVersion)

	// Ping reads statistics from the prefixed workflow tables.
	runtime, err := NewRuntime(root, nil, logger)
	require.NoError(t, err)
	defer runtime.Close()

	require.True(t, runtime.Ping(context.Background()))
}

func TestNewRuntimePostgresBorrowedDBIsNotClosed(t *testing.T) {
	root := &config.Root{
		Database: &config.Database{
			InnerVal: &config.DatabasePostgres{
				Provider: config.DatabaseProviderPostgres,
				Host:     common.NewStringValueDirectInline("localhost"),
				Port:     common.NewIntegerValueDirectInline(5432),
				User:     common.NewStringValueDirectInline("authproxy"),
				Password: common.NewStringValueDirectInline("authproxy"),
				Database: common.NewStringValueDirectInline("authproxy"),
			},
		},
	}
	logger := slog.New(slog.DiscardHandler)

	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	defer db.Close()

	runtime, err := NewRuntime(root, nil, logger, WithPostgresDB(db))
	require.NoError(t, err)

	require.NoError(t, runtime.Close())
	require.NoError(t, db.Ping())
}

// TestWorkflowMigrationsForConfiguredProvider verifies the workflow schema can
// be installed and rolled back alongside AuthProxy's application tables.
func TestWorkflowMigrationsForConfiguredProvider(t *testing.T) {
	ctx := t.Context()
	cfg, _, rawDB := database.MustApplyBlankTestDbConfigRaw(t, nil)
	root := cfg.GetRoot()
	logger := slog.New(slog.DiscardHandler)

	// Compare whole catalogs so an extra unprefixed table also fails the test.
	query := `SELECT name FROM sqlite_master WHERE type = 'table'`
	if root.Database.GetProvider() == config.DatabaseProviderPostgres {
		query = `SELECT tablename FROM pg_tables WHERE schemaname = current_schema()`
	}
	tables := func() []string {
		t.Helper()
		rows, err := rawDB.QueryContext(ctx, query)
		require.NoError(t, err)
		defer rows.Close()

		var names []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			names = append(names, name)
		}
		require.NoError(t, rows.Err())
		return names
	}

	// Only the workflow data tables and their migration tracker should appear.
	before := tables()
	require.NoError(t, RunMigrations(ctx, root, logger, migration.DirectionUp, nil))
	require.ElementsMatch(t, append(before,
		"workflows_instances", "workflows_pending_events", "workflows_history",
		"workflows_activities", "workflows_attributes", "workflows_schema_migrations",
	), tables())

	// Status inspection must read the same migration tracker as the writer.
	status := MigrationStatus(ctx, root)
	require.NoError(t, status.Err)
	require.True(t, status.Compatible())
	require.Equal(t, status.AvailableVersion, *status.CurrentVersion)

	// Each down step removes one migration. The empty tracking table remains.
	for range status.AvailableVersion {
		require.NoError(t, RunMigrations(ctx, root, logger, migration.DirectionDown, nil))
	}
	require.ElementsMatch(t, append(before, "workflows_schema_migrations"), tables())
}

// holdSqliteWriteLock opens an application handle to the configured SQLite file
// the way DependencyManager does, starts a write transaction on it, and returns
// a function that ends the transaction.
func holdSqliteWriteLock(t *testing.T, root *config.Root) (release func()) {
	t.Helper()

	db, err := sql.Open("sqlite3", root.Database.GetDsn()+"&_txlock=immediate")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	tx, err := db.Begin()
	require.NoError(t, err)

	return func() { require.NoError(t, tx.Rollback()) }
}

// requireWaitsForWriteLock asserts that write cannot finish while the
// application holds SQLite's write lock, and succeeds once it is released.
func requireWaitsForWriteLock(t *testing.T, root *config.Root, write func() error) {
	t.Helper()

	release := holdSqliteWriteLock(t, root)
	done := make(chan error, 1)
	go func() { done <- write() }()

	// The write must still be waiting. If it finishes, the two handles do not
	// see each other's locks.
	select {
	case err := <-done:
		release()
		t.Fatalf("write finished (error: %v) while the application held the SQLite write lock", err)
	case <-time.After(300 * time.Millisecond):
	}

	// Releasing the lock lets the waiting write complete normally.
	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("write did not finish after the SQLite write lock was released")
	}
}

// TestSqliteSharesLocksWithApplicationDatabase guards against opening the shared
// SQLite file with a second copy of the SQLite library. Locks do not work
// between two copies in one process, which crashed the server at startup with
// SIGBUS and could corrupt the database.
func TestSqliteSharesLocksWithApplicationDatabase(t *testing.T) {
	newRoot := func(t *testing.T) *config.Root {
		return &config.Root{Database: &config.Database{InnerVal: &config.DatabaseSqlite{
			Provider: config.DatabaseProviderSqlite,
			Path:     filepath.Join(t.TempDir(), "shared.sqlite"),
		}}}
	}
	logger := slog.New(slog.DiscardHandler)
	migrateUp := func(root *config.Root) error {
		return RunMigrations(context.Background(), root, logger, migration.DirectionUp, nil)
	}

	t.Run("migrations", func(t *testing.T) {
		root := newRoot(t)
		requireWaitsForWriteLock(t, root, func() error { return migrateUp(root) })
	})

	t.Run("runtime", func(t *testing.T) {
		// Open the runtime before taking the lock so only its write waits.
		root := newRoot(t)
		require.NoError(t, migrateUp(root))
		runtime, err := NewRuntime(root, nil, logger)
		require.NoError(t, err)
		defer runtime.Close()

		requireWaitsForWriteLock(t, root, func() error {
			_, err := runtime.CreateWorkflowInstance(
				context.Background(),
				client.WorkflowInstanceOptions{InstanceID: "locked"},
				"test-workflow",
			)
			return err
		})
	})
}

// TestSqliteMigrationNormalizesLegacyTimestamps checks that timestamps written
// by the SQLite driver used in earlier releases stay readable after upgrading.
func TestSqliteMigrationNormalizesLegacyTimestamps(t *testing.T) {
	ctx := context.Background()
	root := &config.Root{Database: &config.Database{InnerVal: &config.DatabaseSqlite{
		Provider: config.DatabaseProviderSqlite,
		Path:     filepath.Join(t.TempDir(), "legacy.sqlite"),
	}}}
	logger := slog.New(slog.DiscardHandler)

	// Seed the schema immediately before timestamp normalization.
	legacyVersion := uint(3)
	require.NoError(t, RunMigrations(ctx, root, logger, migration.DirectionUp, &legacyVersion))
	db, err := sql.Open("sqlite3", root.Database.GetDsn())
	require.NoError(t, err)
	defer db.Close()

	// Cover the monotonic suffix, a missing fraction, numeric zone names, and a
	// value that is already in the new form.
	cases := map[string]struct {
		stored string
		want   time.Time
	}{
		"monotonic":     {"2026-12-26 08:57:21.123456 -0600 CST m=+1.234567", time.Date(2026, 12, 26, 14, 57, 21, 123456000, time.UTC)},
		"no fraction":   {"2026-12-26 08:57:21 +0000 UTC", time.Date(2026, 12, 26, 8, 57, 21, 0, time.UTC)},
		"numeric zone":  {"2026-12-26 08:57:21.5 +0545 +0545 m=-0.5", time.Date(2026, 12, 26, 3, 12, 21, 500000000, time.UTC)},
		"already valid": {"2026-12-26 08:57:21.5-06:00", time.Date(2026, 12, 26, 14, 57, 21, 500000000, time.UTC)},
	}
	for id, tc := range cases {
		for _, statement := range []string{
			`INSERT INTO workflows_instances (id, execution_id, state, completed_at, locked_until, sticky_until) VALUES (?1, 'e', 1, ?2, ?2, ?2)`,
			`INSERT INTO workflows_pending_events (id, sequence_id, instance_id, execution_id, event_type, timestamp, schedule_event_id, visible_at) VALUES (?1, 1, 'i', 'e', 1, ?2, 1, ?2)`,
			`INSERT INTO workflows_history (id, sequence_id, instance_id, execution_id, event_type, timestamp, schedule_event_id, visible_at) VALUES (?1, 1, 'i', 'e', 1, ?2, 1, ?2)`,
			`INSERT INTO workflows_activities (id, instance_id, execution_id, event_type, timestamp, schedule_event_id, visible_at, locked_until) VALUES (?1, 'i', 'e', 1, ?2, 1, ?2, ?2)`,
		} {
			_, err := db.ExecContext(ctx, statement, id, tc.stored)
			require.NoError(t, err)
		}
	}
	// NULL means "not set" and must survive the rewrite.
	_, err = db.ExecContext(ctx, `INSERT INTO workflows_instances (id, execution_id, state) VALUES ('unset', 'e', 0)`)
	require.NoError(t, err)

	require.NoError(t, RunMigrations(ctx, root, logger, migration.DirectionUp, nil))

	// Every timestamp column now reads back as the original instant.
	for table, columns := range map[string][]string{
		"workflows_instances":      {"completed_at", "locked_until", "sticky_until"},
		"workflows_pending_events": {"timestamp", "visible_at"},
		"workflows_history":        {"timestamp", "visible_at"},
		"workflows_activities":     {"timestamp", "visible_at", "locked_until"},
	} {
		for _, column := range columns {
			for id, tc := range cases {
				var got time.Time
				require.NoError(t, db.QueryRowContext(ctx, "SELECT "+column+" FROM "+table+" WHERE id = ?", id).Scan(&got))
				require.True(t, tc.want.Equal(got), "%s.%s for %q: want %s, got %s", table, column, id, tc.want, got)
			}
		}
	}
	var unset sql.NullTime
	require.NoError(t, db.QueryRowContext(ctx, `SELECT completed_at FROM workflows_instances WHERE id = 'unset'`).Scan(&unset))
	require.False(t, unset.Valid)
}
