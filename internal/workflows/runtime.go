package workflows

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	wfbackend "github.com/cschleiden/go-workflows/backend"
	"github.com/cschleiden/go-workflows/backend/history"
	"github.com/cschleiden/go-workflows/backend/postgres"
	"github.com/cschleiden/go-workflows/backend/sqlite"
	"github.com/cschleiden/go-workflows/client"
	wfcore "github.com/cschleiden/go-workflows/core"
	"github.com/cschleiden/go-workflows/diag"
	"github.com/cschleiden/go-workflows/registry"
	wfworker "github.com/cschleiden/go-workflows/worker"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/golang-migrate/migrate/v4"
	migratedatabase "github.com/golang-migrate/migrate/v4/database"
	migratepostgres "github.com/golang-migrate/migrate/v4/database/postgres"
	migratesqlite "github.com/golang-migrate/migrate/v4/database/sqlite3"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/mattn/go-sqlite3"
	"github.com/rmorlok/authproxy/internal/aptelemetry"
	"github.com/rmorlok/authproxy/internal/migration"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
)

const (
	DefaultQueue = wflib.QueueDefault

	// Both backends share the application database. Keep their table names
	// and migration tracker in sync with the backend's migration source.
	workflowTablePrefix     = "workflows_"
	workflowMigrationsTable = workflowTablePrefix + "schema_migrations"
)

// Runtime owns the go-workflows backend and client used by AuthProxy.
type Runtime struct {
	backend wfbackend.Backend
	client  *client.Client
	db      *sql.DB
	// closeDB is true when db was opened by the runtime (SQLite) and must be
	// closed with it. It is false when db is borrowed (PostgreSQL).
	closeDB bool
}

// Starter is the part of the workflow client used by core to submit work.
type Starter interface {
	CreateWorkflowInstance(
		ctx context.Context,
		options client.WorkflowInstanceOptions,
		workflow wflib.Workflow,
		args ...any,
	) (*wflib.Instance, error)
	StartOrObserveWorkflowInstance(ctx context.Context, start WorkflowStart) (*wflib.Instance, error)
}

// TaskReader resolves an execution-specific task without access to its target.
type TaskReader interface {
	GetWorkflowInstanceState(
		ctx context.Context,
		instance *wflib.Instance,
	) (wfcore.WorkflowInstanceState, error)
	GetWorkflowInstanceHistory(
		ctx context.Context,
		instance *wflib.Instance,
		lastSequenceID *int64,
	) ([]*history.Event, error)
}

// Client combines submission with execution-specific polling and cancellation.
// Cancellation is a request, and does not wait for a worker to acknowledge it.
type Client interface {
	Starter
	TaskReader
	CancelWorkflowInstance(ctx context.Context, instance *wflib.Instance) error
}

type RuntimeOption func(*runtimeOptions)

type runtimeOptions struct {
	postgresDB *sql.DB
}

func WithPostgresDB(db *sql.DB) RuntimeOption {
	return func(o *runtimeOptions) {
		o.postgresDB = db
	}
}

// openSqliteDB opens the workflow handle to the application's SQLite file.
//
// It must use the same driver as the rest of AuthProxy, mattn/go-sqlite3
// ("sqlite3"), and never modernc.org/sqlite ("sqlite"), which is what
// go-workflows opens by default. Those are two separate copies of SQLite, and
// SQLite's POSIX file locks do not exclude each other within one process unless
// a single copy tracks them. With both copies on one file, each ignores the
// other's locks: one can truncate the WAL shared memory while the other has it
// mapped (SIGBUS), or both can write at once and corrupt the database.
// See https://www.sqlite.org/howtocorrupt.html section 2.2.1.
//
// The handle is limited to one connection because go-workflows expects its
// SQLite access to be serialized. Transactions take the write lock immediately,
// and wait up to five seconds for writers on the application's own handle. The
// caller must close the returned handle.
func openSqliteDB(cfg *sconfig.DatabaseSqlite) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", fmt.Sprintf(
		"file:%s?_txlock=immediate&_busy_timeout=5000&_journal_mode=WAL",
		cfg.Path,
	))
	if err != nil {
		return nil, fmt.Errorf("open workflow sqlite database: %w", err)
	}
	db.SetMaxOpenConns(1)

	// sql.Open is lazy, so connect now to report an unusable path here.
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping workflow sqlite database: %w", err)
	}

	return db, nil
}

// NewRuntime constructs the workflow runtime on the configured application
// database. SQLite gets its own handle, owned by the runtime; PostgreSQL
// requires a borrowed handle from WithPostgresDB. Migrations are not applied
// here; see RunMigrations.
func NewRuntime(
	root *sconfig.Root,
	telemetry *aptelemetry.Providers,
	logger *slog.Logger,
	opts ...RuntimeOption,
) (*Runtime, error) {
	if root == nil || root.Database == nil {
		return nil, fmt.Errorf("database configuration is required")
	}

	runtimeOpts := &runtimeOptions{}
	for _, opt := range opts {
		opt(runtimeOpts)
	}

	backendOptions := []wfbackend.BackendOption{
		wfbackend.WithLogger(logger),
	}

	if telemetry != nil && telemetry.TracerProvider != nil {
		backendOptions = append(backendOptions, wfbackend.WithTracerProvider(telemetry.TracerProvider))
	}

	var (
		b       wfbackend.Backend
		db      *sql.DB
		closeDB bool
	)

	switch cfg := root.Database.InnerVal.(type) {
	case *sconfig.DatabaseSqlite:
		// Use the same database file as the primary application database, but
		// keep go-workflows migrations disabled here. AuthProxy runs migrations
		// centrally from DependencyManager so multi-worker startup is serialized.
		var err error
		db, err = openSqliteDB(cfg)
		if err != nil {
			return nil, err
		}
		closeDB = true

		b = sqlite.NewSqliteBackendWithDB(
			db,
			sqlite.WithTablePrefix(workflowTablePrefix),
			sqlite.WithApplyMigrations(false),
			sqlite.WithBackendOptions(backendOptions...),
		)

	case *sconfig.DatabasePostgres:
		db = runtimeOpts.postgresDB
		if db == nil {
			return nil, fmt.Errorf("workflow postgres database handle is required")
		}
		if err := db.Ping(); err != nil {
			return nil, fmt.Errorf("ping workflow postgres database: %w", err)
		}

		b = postgres.NewPostgresBackendWithDB(
			db,
			postgres.WithTablePrefix(workflowTablePrefix),
			postgres.WithApplyMigrations(false),
			postgres.WithBackendOptions(backendOptions...),
		)

	default:
		return nil, fmt.Errorf("workflow database provider %q is not supported", root.Database.GetProvider())

	}

	return &Runtime{
		backend: b,
		client:  client.New(b),
		db:      db,
		closeDB: closeDB,
	}, nil
}

type MigrateOption func(*migrateOptions)

type migrateOptions struct {
	postgresDB *sql.DB
}

func WithPostgresMigrationDB(db *sql.DB) MigrateOption {
	return func(o *migrateOptions) {
		o.postgresDB = db
	}
}

// migrationSource selects the same prefixed SQL for version inspection and
// migration runs. The fork owns the schema, while AuthProxy coordinates when
// to migrate and which database handle to use.
func migrationSource(provider sconfig.DatabaseProvider) (fs.FS, error) {
	switch provider {
	case sconfig.DatabaseProviderSqlite:
		return sqlite.MigrationSource(workflowTablePrefix)
	case sconfig.DatabaseProviderPostgres:
		return postgres.MigrationSource(workflowTablePrefix)
	default:
		return nil, fmt.Errorf("workflow database provider %q is not supported", provider)
	}
}

// MigrationStatus returns the status of the workflow database migrations.
func MigrationStatus(
	ctx context.Context,
	root *sconfig.Root,
) migration.Status {
	if root == nil || root.Database == nil {
		return migration.UnavailableStatus(
			migration.TargetWorkflows,
			"", // provider
			0,  // available
			fmt.Errorf("database configuration is required"),
		)
	}

	provider := root.Database.GetProvider()
	files, err := migrationSource(provider)
	if err != nil {
		return migration.UnavailableStatus(migration.TargetWorkflows, provider, 0, err)
	}
	latest, err := migration.LatestVersion(files, ".")
	if err != nil {
		return migration.UnavailableStatus(migration.TargetWorkflows, provider, 0, err)
	}

	return migration.Inspect(
		ctx,
		migration.TargetWorkflows,
		root.Database,
		workflowMigrationsTable,
		latest,
	)
}

// RunMigrations runs the workflow database migrations.
func RunMigrations(
	ctx context.Context,
	root *sconfig.Root,
	logger *slog.Logger,
	direction migration.Direction,
	version *uint,
	opts ...MigrateOption,
) error {
	if root == nil || root.Database == nil {
		return fmt.Errorf("database configuration is required")
	}

	migrateOpts := &migrateOptions{}
	for _, opt := range opts {
		opt(migrateOpts)
	}

	switch cfg := root.Database.InnerVal.(type) {

	case *sconfig.DatabaseSqlite:
		db, err := openSqliteDB(cfg)
		if err != nil {
			return err
		}
		defer db.Close()
		return migrateDB(ctx, db, sconfig.DatabaseProviderSqlite, direction, version)

	case *sconfig.DatabasePostgres:
		db := migrateOpts.postgresDB
		if db == nil {
			var err error
			db, err = sql.Open("pgx", cfg.GetDsn())
			if err != nil {
				return fmt.Errorf("open workflow postgres database: %w", err)
			}
			defer db.Close()
		}

		return migrateDB(ctx, db, sconfig.DatabaseProviderPostgres, direction, version)

	default:
		return fmt.Errorf("workflow database provider %q is not supported", root.Database.GetProvider())
	}
}

// migrateDB runs the selected backend's migrations under AuthProxy's dedicated
// workflow migration tracker, leaving the application schema version alone.
func migrateDB(
	ctx context.Context,
	db *sql.DB,
	provider sconfig.DatabaseProvider,
	direction migration.Direction,
	version *uint,
) error {
	files, err := migrationSource(provider)
	if err != nil {
		return err
	}
	source, err := iofs.New(files, ".")
	if err != nil {
		return fmt.Errorf("creating workflow migration source: %w", err)
	}

	var driver migratedatabase.Driver
	switch provider {
	case sconfig.DatabaseProviderPostgres:
		driver, err = migratepostgres.WithInstance(db, &migratepostgres.Config{
			MigrationsTable: workflowMigrationsTable,
		})
	case sconfig.DatabaseProviderSqlite:
		driver, err = migratesqlite.WithInstance(db, &migratesqlite.Config{
			MigrationsTable: workflowMigrationsTable,
		})
	}
	if err != nil {
		return fmt.Errorf("creating workflow migration instance: %w", err)
	}

	m, err := migrate.NewWithInstance("iofs", source, string(provider), driver)
	if err != nil {
		return fmt.Errorf("creating workflow migration: %w", err)
	}

	if err := migration.Apply(ctx, m, direction, version); err != nil {
		return fmt.Errorf("running workflow migrations: %w", err)
	}

	return nil
}

func (r *Runtime) Backend() wfbackend.Backend {
	return r.backend
}

func (r *Runtime) DiagnosticBackend() (diag.Backend, error) {
	if r == nil || r.backend == nil {
		return nil, fmt.Errorf("workflow runtime is required")
	}

	backend, ok := r.backend.(diag.Backend)
	if !ok {
		return nil, fmt.Errorf("workflow backend does not support diagnostics")
	}

	return backend, nil
}

func (r *Runtime) Client() Client {
	return r
}

// CreateWorkflowInstance starts a workflow. The backend returns
// ErrInstanceAlreadyExists when an active execution already owns this ID.
func (r *Runtime) CreateWorkflowInstance(
	ctx context.Context,
	options client.WorkflowInstanceOptions,
	workflow wflib.Workflow,
	args ...any,
) (*wflib.Instance, error) {
	return r.client.CreateWorkflowInstance(ctx, options, workflow, args...)
}

func (r *Runtime) GetWorkflowInstanceState(ctx context.Context, instance *wflib.Instance) (wfcore.WorkflowInstanceState, error) {
	return r.client.GetWorkflowInstanceState(ctx, instance)
}

// CancelWorkflowInstance requests cancellation of one execution. A later run
// with the same stable instance ID is unaffected.
func (r *Runtime) CancelWorkflowInstance(ctx context.Context, instance *wflib.Instance) error {
	return r.client.CancelWorkflowInstance(ctx, instance)
}

func (r *Runtime) GetWorkflowInstanceHistory(ctx context.Context, instance *wflib.Instance, lastSequenceID *int64) ([]*history.Event, error) {
	return r.backend.GetWorkflowInstanceHistory(ctx, instance, lastSequenceID)
}

// RemoveWorkflowInstances permanently deletes finished workflow instances and their history that match options.
func (r *Runtime) RemoveWorkflowInstances(ctx context.Context, options ...wfbackend.RemovalOption) error {
	return r.client.RemoveWorkflowInstances(ctx, options...)
}

func (r *Runtime) Ping(ctx context.Context) bool {
	if r == nil || r.backend == nil {
		return false
	}

	pingCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	_, err := r.backend.GetStats(pingCtx)
	return err == nil
}

func (r *Runtime) Close() error {
	if r == nil {
		return nil
	}

	var closeErr error
	if r.backend != nil {
		closeErr = r.backend.Close()
	}
	if r.closeDB && r.db != nil {
		if err := r.db.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}

	return closeErr
}

type Worker struct {
	inner *wfworker.Worker
}

func NewWorker(runtime *Runtime, options *wfworker.Options) (*Worker, error) {
	if runtime == nil || runtime.backend == nil {
		return nil, fmt.Errorf("workflow runtime is required")
	}

	return &Worker{
		inner: wfworker.New(runtime.backend, options),
	}, nil
}

func (w *Worker) RegisterWorkflow(workflow wflib.Workflow, opts ...registry.RegisterOption) error {
	return w.inner.RegisterWorkflow(workflow, opts...)
}

func (w *Worker) RegisterActivity(activity wflib.Activity, opts ...registry.RegisterOption) error {
	return w.inner.RegisterActivity(activity, opts...)
}

func (w *Worker) Start(ctx context.Context) error {
	return w.inner.Start(ctx)
}

func (w *Worker) WaitForCompletion() error {
	return w.inner.WaitForCompletion()
}
