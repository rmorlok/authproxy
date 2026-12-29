# internal/database — Agent Guide

## Overview

This package provides the database layer for AuthProxy. It supports two providers: **SQLite** and **PostgreSQL**. Both must always be kept in sync.

## Schema & Migrations

Migration files live in two parallel directories:
- `migrations/sqlite/` — SQLite DDL (uses `datetime`, `integer` for booleans)
- `migrations/postgres/` — PostgreSQL DDL (uses `timestamptz`, `boolean`)

**Critical rule:** Every schema change must be applied to **both** migration directories. The files must define the same logical schema with provider-appropriate types. Common type mappings:

| SQLite | PostgreSQL |
|---|---|
| `datetime` | `timestamptz` |
| `integer` (0/1) | `boolean` |
| `text` | `text` |
| `text` (JSON data) | `jsonb` |

Migrations are embedded via `//go:embed migrations/**/*.sql` in `migrate.go` and applied automatically at startup using `golang-migrate`.

## Entity Pattern

Each database entity follows a consistent struct pattern:

1. **Table constant:** `const ActorTable = "actors"`
2. **Struct** with fields mapping to columns
3. **`cols()`** — returns column name slice in fixed order
4. **`fields()`** — returns pointer slice for `Scan()` in same order as `cols()`
5. **`values()`** — returns value slice for `Insert` in same order as `cols()`

When adding a column, you must update **all three methods** (`cols`, `fields`, `values`) in the same order. The order must match across all three and must match the column order in the migration.

## Soft Deletes

All entities use soft deletes via a nullable `deleted_at` column. Queries must include `WHERE deleted_at IS NULL` to exclude deleted records (use `sq.Eq{"deleted_at": nil}`).

## Resource Change Events

Every resource records its changes in the `resource_changes` outbox
(`resource_change.go`), in the same transaction as the write, **whether or not
any subscriber watches its kind today**. Subscribers can then depend on any
resource without first retrofitting its writes. The design is in
`docs/src/content/docs/development/design/resource-change-events.md`.

A resource is a row the API manages as its own object: actors, connections,
connectors, keys, namespaces, rate limits, ToolSets and Tools. Rows that only
support a resource, such as connector and ToolSet generations, ToolSet
bindings, Tool revisions, OAuth2 tokens, API key credentials, probe outcomes and
data encryption keys, are not resources. Their writes record a change for the
resource they belong to when they change it: a generation's state is its
connector's or ToolSet's change, and a binding that installs or retires Tools
records each Tool's change. Creating or removing a binding records
`Membership` on its connection, even a deleted one. It is not `State`, because
the ToolSet subscriber reconciles on connection State and would otherwise
queue another pass for every binding its passes write.

When you add a resource:

1. Add a `ResourceChangeKind` constant (stable, never renamed) and re-export it
   in `internal/core/resource_change.go`. There is no "untracked" kind.
2. Record a change in **every** write method, using the same aspects as the
   other kinds:

   | Write | Aspects |
   |---|---|
   | Create, or restore from a tombstone | `Created \| Labels` |
   | Lifecycle or status change (`state`, health, setup progress, a generation's state) | `State` |
   | Definition change, including a rename | `Spec` (a rename is `Spec \| Labels`, since the name is an implicit label) |
   | Effective label change, including carried-forward labels | `Labels` |
   | Annotation change | `Annotations` |
   | Soft delete | `Deleted` |

   A write that changes several aspects records them in one change. A write
   that changes nothing, such as setting the current state or the same labels,
   records nothing. Storage bookkeeping, such as re-encryption under a new data
   encryption key, metadata-neutral lock writes and purging rows that are
   already soft-deleted, is not a change. A hard delete that cascades onto a
   resource that is still live must record that resource's `Deleted` first, as
   `PurgeSoftDeletedRecords` does for Tools under a purged connection or
   namespace.
3. Run the write through `transactionWithResourceChanges` and record with the
   recorder it passes in. For a transaction you manage yourself, use
   `resourceChangeRecorderForTx` and call `committed()` only after a successful
   commit. Never insert into `resource_changes` directly.
4. Prefer the shared helpers, which record for you: `updateOneAndRecord`
   (conditional single-row writes, such as deletes), `setStateAndRecord`,
   `updateLiveRowAndRecord`, `updateAndRecordEach` (bulk writes),
   `updateResourceNameAndSelfLabels`, `writeRecomputedLabels` (carry-forward
   refresh), and `recordLabelsChange` / `recordAnnotationsChange` after the
   label and annotation helpers. Give the resource a `recompute*LabelsTx` built
   on `writeRecomputedLabels` if it inherits labels.
5. Add the kind to `TestEveryResourceKindRecordsChanges`
   (`resource_change_kinds_test.go`), covering each write method, and run it on
   both providers.

Use `Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate))` on read-modify-write
queries so a concurrent PostgreSQL writer can't cause a missed or duplicate
change. This suffix is empty on SQLite. If writers must serialize before the
first read on both providers, start the transaction with `lockRow` or
`lockExistingRow` from `row_lock.go`. Supply a unique predicate and include
`deleted_at IS NULL` unless the operation also needs to lock tombstones.

## Encrypted Fields

Tables with encrypted data use `encfield.EncryptedField` which serializes as JSON (`{"id":"dek_xxx","d":"base64..."}`). Fields can be pointer (`*encfield.EncryptedField`) for nullable columns or value type for required columns.

The re-encryption registry (`reencrypt_registry.go`) tracks which tables/columns contain encrypted fields. When adding a new encrypted column:
1. Add the column to both migration files
2. Add `EncryptedAt *time.Time` if the table doesn't already have it
3. Register the field in an `init()` function using `RegisterEncryptedField()`
4. Update `cols()`, `fields()`, `values()` for both the encrypted column and `encrypted_at`

## Default List Order

Every listing has a total, stable order so offset pages neither repeat nor skip rows. `listPaging.apply` orders by the listing's key column ascending when the caller sets no `OrderBy`, and breaks ties in a caller-chosen order with the key in the same direction. Pass a default order to `apply`/`applyOrdered` only when it differs from key order, as connector generations do (`c.id`, then `generation` ascending). Generation and revision listings default to generation ascending. The public defaults are documented in `docs/src/content/docs/reference/api.md` (List order and pagination); update that table when a listing's default changes.

## Key-Ordered Listings

Offset paging skips rows when a walk updates or removes what it visits, because the remaining rows shift under the offset. Key-ordered listings page by a unique, immutable key instead. `listPaging[F]` (`list_paging.go`) owns a listing's page size, order and position in both modes. The connection, namespace, key, rate limit, actor, connector, and connector generation listings support them. Namespaces key by `path`, connector generations by the generation row's `id`, and the rest by `id`:

- **`Enumerate`** uses key order unless the caller set `OrderBy` or continued from an offset cursor, so walks that write are safe by default. Do not rely on any other visit order.
- **`ResumeAfter(position)`** selects key order explicitly, for `FetchPage` or for continuing a walk from `PageResult.Position`. Combining it with `OrderBy` returns `ErrInvalidListQuery`.
- **`FetchPage`** otherwise stays offset paged for API callers.
- **Limits:** rows inserted behind the position are not seen until the next walk, and the core list wrappers do not carry `Position`.

To add support, embed `listPaging[F]` in the filters in place of their own limit, offset and order fields, then follow an existing listing: `apply` adds paging to the query, `nextPage` advances past the fetched rows, and `startEnumerate` begins `Enumerate`. Use `applyOrdered` instead of `apply` when order fields do not name a query column directly, as in the joined connector listings. The key column must be unique and immutable.

Every `List*Executor` interface also exposes `OverrideLimit(int32)` so API routes can honor a per-request `?limit=` override alongside `?continue=...`. Store the override in an unserialized (`json:"-"`) field (as `listPaging.overrideLimit` does) so the original `LimitVal` serialized into subsequent continuation tokens is preserved and omitting `limit` on later pages defaults back to the original page size. See "List pagination and continuation conventions" in the root [`AGENTS.md`](../../AGENTS.md).

## Task Checkpoints

Long-running background tasks save and resume progress with `TaskCheckpointer[T]` (`task_checkpoint.go`), rather than adding their own progress tables. Create one per run, `Load` once, `Save` as work completes, and `Clear` when finished. See `internal/database/tasks/task_reconcile_carry_forward_labels.go` for a complete example.

- **Key:** `TaskCheckpointKey` is the asynq task type plus an optional scope for parameterized tasks. Do not use asynq's task ID: it changes on every scheduled enqueue, so a later run could not find the progress.
- **Payload:** a task-defined type stored as JSON. Keep it compatible across releases, and handle `ErrInvalidTaskCheckpointPayload` from `Load` if it might not be.
- **TTL:** applied on every save, and it must comfortably exceed the gap between saves, including the gap between scheduled runs. Expired checkpoints count as missing immediately; the `database:cleanup_expired_task_checkpoints` task only reclaims storage.
- **Overlapping runs:** every write is a compare-and-swap on an opaque revision. `ErrTaskCheckpointConflict` means another run owns the work, so stop and report success instead of retrying.
- **Repeated work:** saves are not idempotent and progress is at-least-once, so work since the last save must be safe to repeat.

## Provider-Specific SQL

SQLite and PostgreSQL have different JSON functions. When writing raw SQL expressions involving JSON:
- **SQLite:** `json_extract(col, '$.key')`
- **PostgreSQL:** `col ->> 'key'` (columns storing JSON use native `jsonb` type, no cast needed)

Use `s.cfg.GetProvider()` to branch:
```go
if s.cfg.GetProvider() == config.DatabaseProviderPostgres {
    // Postgres syntax
} else {
    // SQLite syntax
}
```

The label selector system (`label_selector.go`) demonstrates this pattern.

## Squirrel Query Builder

All queries use the `squirrel` query builder via `s.sq`, which is pre-configured with the correct placeholder format per provider (`?` for SQLite, `$1` for Postgres). Always use `s.sq` rather than constructing queries manually.

## Interface & Mocks

The `DB` interface in `interface.go` defines all public methods. Mocks are generated with:
```bash
go generate ./internal/database/...
```

This runs `mockgen` as specified by the `//go:generate` directive in `interface.go`. After modifying the interface, always regenerate mocks.

## Testing

### Running Tests

Tests default to SQLite. To run against PostgreSQL, source the `.env` file in the project root before running tests:

```bash
# SQLite (default)
go test ./internal/database/...

# PostgreSQL — load credentials from .env, then run
set -a && source .env && set +a && go test ./internal/database/...
```

The `.env` file at the project root contains the PostgreSQL connection credentials. The test helper (`test_db.go`) calls `util.LoadDotEnv()`, which walks up from the current working directory loading every `.env` file it finds (nearest wins), so tests pick up the `.env` file when it exists. The key variables to look for in `.env` are:

- `AUTH_PROXY_TEST_DATABASE_PROVIDER` — must be set to `postgres` to enable PostgreSQL tests
- `POSTGRES_TEST_HOST` — database host (typically `localhost`)
- `POSTGRES_TEST_PORT` — database port (typically `5432`)
- `POSTGRES_TEST_USER` — database user
- `POSTGRES_TEST_PASSWORD` — database password
- `POSTGRES_TEST_DATABASE` — database name
- `POSTGRES_TEST_OPTIONS` — connection options (typically `sslmode=disable`)
- `POSTGRES_TEST_MAX_PARALLEL` — max parallel test databases
- `POSTGRES_TEST_MAX_CONNS` — max connections per test database

If the `.env` file does not exist, PostgreSQL tests cannot run. Tests will default to SQLite only, which is insufficient — schema or query differences between providers will go undetected. If you find that `.env` is missing, warn the user that PostgreSQL tests are being skipped and that both providers must be tested before changes are considered complete.

**Critical rule:** Always run tests on **both** SQLite and PostgreSQL before considering work complete.

### App metrics database (separate)

The `internal/app_metrics` package uses a *separate* database from this one and supports **three** providers: SQLite, PostgreSQL, and ClickHouse. It has its own selector env var so the two layers can be chosen independently:

- `AUTH_PROXY_APP_METRICS_TEST_DATABASE_PROVIDER` — `sqlite` | `postgres` | `clickhouse` (default `sqlite`).
- Postgres reuses the `POSTGRES_TEST_*` pool above; pgtestdb creates an isolated per-test database against that shared server.
- ClickHouse uses `CLICKHOUSE_TEST_{HOST,PORT,USER,PASSWORD,DATABASE,MAX_PARALLEL}`; the harness creates a unique per-test database (dropped on cleanup).

Use `app_metrics.MustNewBlankRequestEventsStore(t)` to get a migrated store/retriever pair driven by whichever provider is selected.

**Critical rule:** Schema changes to the app_metrics request-events table must land in **all three** migration trees (`internal/app_metrics/migrations/{sqlite,postgres,clickhouse}`) — they share a single `app_metrics_request_events` schema and the test matrix in CI will fail any cell whose provider hasn't been updated.

### Test Setup

Use `MustApplyBlankTestDbConfigRaw(t, nil)` to get a fresh migrated database with a `root` namespace pre-created. This returns `(config, DB, *sql.DB)` where the raw `*sql.DB` can be used for direct SQL when needed.

### Raw SQL in Tests

When using `rawDb.Exec()` for test setup, **do not use `?` placeholders** — they work in SQLite but fail in PostgreSQL (which expects `$1`). Instead, use `fmt.Sprintf` to inline values:

```go
// WRONG — fails on PostgreSQL
rawDb.Exec(`UPDATE namespaces SET key_id = ? WHERE path = 'root'`, ekId)

// CORRECT — works on both
rawDb.Exec(fmt.Sprintf(`UPDATE namespaces SET key_id = '%s' WHERE path = 'root'`, ekId))
```

### Timezone Handling in Tests

PostgreSQL `timestamptz` columns return times in the local timezone, while SQLite returns UTC. When comparing times in tests, use `time.Equal()` instead of `require.Equal()`:

```go
// WRONG — fails on PostgreSQL due to timezone difference
require.Equal(t, expectedTime, actualTime)

// CORRECT — compares the instant, ignoring timezone representation
require.True(t, expectedTime.Equal(actualTime))
```

### Timestamp Precision

PostgreSQL stores microseconds, while Go's clock has nanosecond precision on Linux. A value that was written and then read back can therefore differ from the one held in memory. macOS clocks tick in microseconds, so this kind of bug passes locally and fails only on Linux CI with PostgreSQL.

- **Writes that return a record built in memory** must use a timestamp the database stores exactly. Tool and ToolSet writes use `toolStorageTime(ctx)`. A `RETURNING` clause or a re-read also gives the stored value.
- **Tests must not rely on the machine's clock to show this.** Use a fixed clock with sub-microsecond digits, so the mismatch reproduces on every platform and in both providers:

```go
ctx := apctx.WithFixedClock(context.Background(), time.Date(2026, 10, 30, 12, 0, 0, 123456789, time.UTC))
```

- **Compare a write's result with a later read**, not only with the input. Immutability checks such as `metadata.createdAt` compare these values too, so a mismatch can surface as a validation error far from the write.

### Enumerate Pattern

Pagination in enumerate methods uses a consistent pattern:
- Page size of 100
- Request `pageSize + 1` rows to detect if more pages exist
- Callback receives the page and a `lastPage` boolean
- Callback returns `(stop bool, err error)`

## Verification Checklist

After making changes to this package:

1. Both migration files updated (if schema changed)
2. Entity struct + `cols()`/`fields()`/`values()` updated in sync
3. Every write to a resource records its change in the outbox, and
   `TestEveryResourceKindRecordsChanges` covers it (see Resource Change Events)
4. `interface.go` updated (if public methods changed)
5. Mocks regenerated: `go generate ./internal/database/...`
6. Package builds: `go build ./internal/database/...`
7. Tests pass on SQLite: `go test ./internal/database/...`
8. Tests pass on PostgreSQL: `set -a && source .env && set +a && go test ./internal/database/...`
9. Writes returning in-memory timestamps are covered by a test using a sub-microsecond fixed clock
