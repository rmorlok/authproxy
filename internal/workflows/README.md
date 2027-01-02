# Workflows

This package adapts go-workflows runtime, client, worker, and diagnostic APIs
for AuthProxy. The persisted workflow history and argument encoding are private
go-workflows protocols, not AuthProxy API resources.

The `rmorlok/go-workflows` fork owns the SQLite and PostgreSQL schemas.
AuthProxy reads the backend's `MigrationSource` for both status and migration
runs. The central migration runner uses the application database, the
`workflows_` table prefix and the `workflows_schema_migrations` tracker.
Backend auto-migration stays disabled so workers cannot race the runner.
SQLite uses the same driver as the application for both migrations and runtime
access. Pin the same fork revision in the root and integration test modules.

The prefixed schema starts empty. The migrations leave any old unprefixed
tables untouched and do not import their workflow executions.

## Recovering a running task

For a single-input action, authorize each request before calling
`StartOrObserveWorkflowInstance`. Use `NewWorkflowStart` with a stable instance
ID and compare the immutable identity in the stored input. For a namespace
this includes the path and creation time. A retry cannot extend the deadline.
Set `ObserveOnly` if the resource state disallows starting another execution.
Bind a new task token to the caller using the returned execution ID.

Apply PostgreSQL migration 2 or SQLite migration 5 before starting workers
or API servers. The backend enforces one active execution per instance ID.
If an older database contains duplicate active IDs, resolve them before
upgrading. The migration fails if it cannot create the unique index.

On a duplicate start, `GetActiveWorkflowInstance` returns the original
inputs from the pending start or recorded history. AuthProxy checks the
workflow name, queue and target before returning that execution. If it
has already finished, the caller must repeat admission before starting again.

Durable workflow registrations include a version suffix such as `.v1`, and
their Go input types carry the same version. Current workflow inputs contain
scalar AuthProxy IDs and operation parameters; none embeds a v1alpha1 resource
object. The task/queue/workflow API migration therefore leaves persisted
arguments, retry behavior, resume behavior, and idempotent instance IDs intact.
Any future workflow input that embeds a resource must use a new registration
name and input type rather than changing a persisted definition in place.

## Connector retirement

`core.connector.destroy.v1` records the absolute deadline at submission. Its
first activity closes admission. It starts or joins `core.connector.disconnect_all.v1`,
which owns the individual disconnect subworkflows. Destroy records the exact
disconnect-all execution and checks it with durable timers. A native subworkflow
would require the parent to await cancellation acknowledgement, so a blocked
provider could hold up local cleanup past the deadline.

Destroy starts disconnect-all with `deferForceToDestroy` set. If a child
fails to start because an independent disconnect is already active, the
other children can still run. Disconnect-all reports an incomplete batch
and destroy waits for running disconnects before retiring survivors. Older
histories omit this field and keep their original force-remaining step.

Only a confirmed start allows destroy to request cancellation. On timeout or
completion the same finalizer drains surviving connections, archives generations
and verifies the transactional soft delete. Local writes keep retrying after
the remote deadline. A namespace timeout can reuse the finalizer activity for
a prepared connector.

Keep `core.connector.archive.v1` and its activities registered while archive
histories can replay. An archive ends with readable archived generations.
Never redirect an archive request or replay to destroy.
