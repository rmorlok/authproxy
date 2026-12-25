---
title: Recursive namespace deletion
description: How a durable workflow and resource change subscribers cooperate to delete a namespace subtree, verify cleanup, and recover from timeouts.
pagefind: false
banner:
  content: Proposed implementation contract. The namespace DELETE endpoint has not shipped.
---

Deleting a tenant should stop new resources from appearing as soon as the
API accepts the request. Disconnecting its connections can take much longer.
This design splits those two steps. One transaction marks the whole subtree
`destroying`. A durable workflow then waits for cleanup and finalizes each
namespace as soon as its own resources and descendants are soft-deleted.

For example, deleting `root.foo` marks `root.foo`, `root.foo.eu` and
`root.foo.us` together. If a provider is slow to revoke a credential in EU,
US can finish first. The parent stays visible as `destroying` until both
branches and the parent's own resources are gone.

## API and permissions

Add `DELETE /api/v1/namespaces/{path}` to the namespace routes shared by the
API and Admin API. Use the existing `active → destroying → destroyed` states.

| Request | Result |
| --- | --- |
| Delete an active namespace | `202 Accepted` after commit, with the namespace URL in `Location` and an empty body |
| Repeat a deletion in progress | `202` for the same operation, with its original deadline |
| Delete an absent or soft-deleted namespace | `204 No Content` after authorization |
| Read during cleanup | Authorized GET and list calls show `status.state = destroying` |
| Read after completion | GET returns `404` and lists omit the namespace |
| Create or restore inside a destroying subtree | `409 Conflict` |

**Protect `root` unconditionally**, including for callers with wildcard grants.
Return `409` for a protected target and `400` for a malformed path. Also reject
deletion if startup configuration still requires an actor or rate limit in the
subtree. [Namespace migration](https://github.com/rmorlok/authproxy/blob/2f0e1287/internal/core/service_migration.go#L36-L99)
requires those paths to be active and provisions missing paths. Remove those
configuration entries before retrying.

Add `delete` on `namespaces` to the
[permission matrix](/security/permission-resources-and-verbs/) when the route
ships. This verb authorizes cleanup of all resources owned by the permitted
subtree. Individual resource verbs are unnecessary for that cascade.

| Target | Required effective scope for `namespaces:delete` |
| --- | --- |
| `root` | Deletion is always prohibited |
| `root.foo` with no live children | An exact grant on `root.foo` suffices |
| `root.foo` with live descendants | Recursive scope covering `root.foo.**`, such as `root.foo.**` or `root.**` |

Use the [effective grants](https://github.com/rmorlok/authproxy/blob/2f0e1287/internal/apauth/core/resource_grants.go#L11-L60)
after intersecting actor permissions with JWT restrictions. Honor resource ID
limits using each namespace's full path. Determine whether descendants exist
from the complete subtree, including hidden and still-destroying namespaces.
A caller who cannot list a child must still have permission to delete it.
Return `403` for insufficient scope without revealing child paths or changing
any rows. The worker operates on the authorized scope recorded at acceptance,
even if the requesting actor is deleted during cleanup.

## Accept deletion atomically

Add nullable `deletion_id`, `deletion_root` and `deletion_deadline` columns to
`namespaces` on SQLite and PostgreSQL. These are internal fields. A fresh
operation ID distinguishes a deletion from any later reuse of the same path.

1. Lock the target before checking for descendants. Acquire ancestor locks
   in root-to-leaf order to serialize overlapping requests. After obtaining
   the target lock, issue a fresh query so a child committed while waiting
   participates in both authorization and deletion.
2. Select the target and its literal dot-delimited descendants with
   `namespaceMatcherCondition` and the recursive suffix. A raw `LIKE` prefix
   can match siblings because names allow underscores and SQLite folds case.
   Check permissions and protected paths under the lock.
3. In `transactionWithResourceChanges`, set all affected active rows to
   `destroying` with the same operation ID, requested path and absolute
   deadline. Leave `deleted_at` empty. Record one `State` change per changed
   path. Roll back the entire request on failure.
4. If a child already has a deletion operation, keep its original ID and
   deadline. The parent waits for that branch. Requests inside a branch
   already covered by an operation join it. If any legacy `destroying` row
   lacks an operation ID, roll back and return `409` pending explicit repair.
   Never infer authorization from its state alone.

### Prevent new resources

Every create, restore or move into the subtree must check its namespace in
the **same transaction as the write**. Share-lock the relevant namespace
chain on PostgreSQL. On SQLite acquire the writer lock before reading, as in
[ToolSet generation writes](https://github.com/rmorlok/authproxy/blob/2f0e1287/internal/database/tool_set_generation.go#L156-L186).
A racing write either commits in time for cleanup to see it or fails. A
preliminary HTTP check alone leaves a race.

Reject inactive ancestors during explicit and implicit namespace creation.
Cover apply, actor upserts during authentication, generation creation,
binding and inventory writes, notifications and key rotation. Use the
transactional `Created` record as a backstop for creates and restores.
Support rows without that event need explicit guards. Keep cleanup reads,
state transitions and credential revocation possible. Reserve a deleted path
until purge removes its tombstone.

Some [existing writes](https://github.com/rmorlok/authproxy/blob/2f0e1287/internal/database/connection.go#L273-L294)
allow a resource path without a corresponding namespace row. Include those
paths in scope checks and cleanup. An unrepresented descendant path requires
recursive authorization too. Assign its cleanup to the nearest stored
ancestor so a walk of namespace rows cannot strand the resource.

## Workflow and event ownership

Use one durable `core.namespace.delete.v1` workflow per accepted operation.
The parent controls ordering, deadlines and finalization. Resource handlers
own their deletion logic. Existing subscribers keep handling dependencies
that also arise during ordinary resource deletion.

```mermaid
flowchart TD
  A["Commit destroying state and outbox rows"] --> B["Start or resume the parent workflow"]
  B --> C["Run cleanup for eligible branches"]
  C --> D["Await connector and connection workflows"]
  D -->|"Connection deleted"| E["Subscribers retire bindings and generated Tools"]
  C -->|"ToolSet deleted"| E
  D --> F{"Any live resources or descendants?"}
  C -->|"No child workflows"| F
  E -->|"Committed changes"| F
  F -->|"Yes"| G["Recheck or repair pending work"]
  G --> F
  B -->|"Deadline expires"| H["Force remaining local cleanup"]
  H --> F
  F -->|"No"| I["Finalize namespace and advance its parent"]
```

A namespace `State` subscriber rereads the current row. Only the root of a
pending operation starts the workflow. Derive the instance ID from the
operation ID and treat an already-running instance as success. A periodic
`ChangeSweeper` restarts missed or failed operations. This covers a crash
after the API commits and before a workflow starts.

### Why keep a parent workflow?

The [resource change relay](/development/design/resource-change-events/)
marks a batch published once it queues subscriber tasks. Handlers may run
later, more than once or out of order. Changes can merge. Empty namespaces
may produce no child events at all. A cascade driven entirely by events
would still need a finalizer, a deadline and periodic checks for stalled work.

Conversely, putting every dependency in the workflow would duplicate
existing cleanup logic. For example, the
[binding cleanup subscriber](https://github.com/rmorlok/authproxy/blob/2f0e1287/internal/core/task_cleanup_toolset_bindings.go#L13-L73)
already retires generated Tools after a connection or ToolSet is deleted.
Give each action one normal owner. If a subscriber falls behind, the parent
can invoke the same idempotent repair routine. Its hourly sweep alone would
exceed the proposed ten-minute grace period.

### Run independent branches concurrently

Process leaves with no live descendants first. Advance each parent as soon
as all its children finish. Use key-based pagination over shrinking result
sets and limit how many batches and child workflows the coordinator starts
at once. Keep registry lookup and database access inside activities. Return
stable work items to the workflow and follow the
[workflow versioning rules](/development/workflows/) for replay.

| Cleanup owner | Normal behavior |
| --- | --- |
| Connector | Start and await [archive](https://github.com/rmorlok/authproxy/blob/2f0e1287/internal/core/workflow_archive_connector.go#L50-L82) for each owned connector. It runs disconnect-all and archives generations. Verify connection cleanup, then call `DeleteConnector` to soft-delete the connector and generations. |
| Connection | Disconnect a leaf's connections to ancestor connectors individually, even if the ancestor is due for deletion later. Leave inherited connectors untouched. Avoid a second disconnect when archive owns the work. Reuse in-flight work and clean up disconnected rows still lacking `deleted_at`. `DeleteConnection` also retires active credentials and OAuth tokens. |
| ToolSet and Tool | Delete standalone Tools and owned ToolSets, including their generations. Let the existing subscriber retire bindings and generated Tools, including bindings to inherited ToolSets. Check the underlying rows because normal queries can hide them. Preserve immutable revision history under its existing retention policy. |
| Actor, rate limit and notification | Soft-delete by owning namespace. Preserve an ancestor's rate limit even if its rule targets a descendant. Include notifications explicitly because they are outside the canonical resource catalogue. |
| Key | Keep keys available through descendant cleanup and credential revocation. Retire owned keys and their data encryption keys last. Preserve inherited keys and the global key. |

For example, a connection in `root.foo.eu` may use a connector in `root.foo`.
Disconnect it while that connector is still available. Archive the parent
connector once the parent becomes eligible. A connector owned by `root`
survives the entire operation.

## Register cleanup policies

Keep an explicit registry in `internal/core`. Each policy names its resource
kind, cleanup phase and normal owner. These operations let the coordinator
handle a new resource without embedding its implementation in workflow code.

| Operation | Contract |
| --- | --- |
| `Reconcile` | Optional for subscriber-owned work. Otherwise perform one idempotent batch or return child workflow requests. |
| `Remaining` | Required. Supply a live-row check that the database can run in the finalization transaction. Include dependent rows hidden by ordinary queries. |
| `Force` | Required. Finish local cleanup without waiting for a provider or event delivery. |

Compare policies against the [canonical resource catalogue](https://github.com/rmorlok/authproxy/blob/2f0e1287/internal/schema/registry/resources.go#L144-L219).
Use `NewResourceScheme().RegisteredGVKs()` and `Lookup` to exclude list
envelopes. Require exactly one policy per kind, including the coordinator's
Namespace policy. Fail CI and startup for missing or duplicate coverage.
A schema test should also require a cleanup owner or an explicit retention
policy for tables with a namespace or soft-delete column. That catches
support records while preserving event and audit history.

## Verify completion and handle timeouts

In a short transaction, lock the namespace, check the operation ID and
`destroying` state, and run every `Remaining` check. Verify that no live
descendant remains. When all checks pass, set `state = destroyed`,
`deleted_at` and `updated_at` together. Record `State | Deleted` once.
A repeated finalization leaves timestamps unchanged. Keep hard deletion,
events, request logs, metrics and workflow history on their existing
retention schedules.

Use database state as the completion test. For example,
[Key deletion](https://github.com/rmorlok/authproxy/blob/2f0e1287/internal/database/key.go#L402-L457)
currently commits the Key deletion event before separately retiring its data
encryption keys. The latter write emits no further event. Make those writes
atomic or retry and verify both steps. Recheck outstanding work with bounded
backoff even when no new event arrives.

Use **one ten-minute grace period** from acceptance, following the
[connector default](https://github.com/rmorlok/authproxy/blob/2f0e1287/internal/routes/connectors.go#L71).
Pass the remaining time to child workflows with a small reserve. Queue
delays, retries and restarts consume the same budget. Race the parent's
durable timer against child waits, including a child still discovering work.

At expiry, stop waiting and cancel outstanding work owned by this operation.
Rescan unfinished branches, including work that never started. Run `Force`
in dependency order, then repeat the same completion checks. Recover overdue
nested operations under their own IDs. Check operation ownership before
writes so late retries cannot affect a newly created namespace at the same
path. Record normal resource changes on the forced path too.

Forced local deletion cannot guarantee remote credential revocation. Log
failed revocations and the operation ID, and report forced counts by kind.
If a database write fails, keep the namespace visibly `destroying` and retry.
Alert on overdue operations until local cleanup succeeds.

## Verification and rollout

- On SQLite and PostgreSQL, race deletion with child creation, resource
  creation and background restores. Check rollback and isolation from
  similarly named, mixed-case and underscore-containing siblings.
- Reject `root` and exact grants on parents. Exercise a leaf, a hidden
  descendant, restricted IDs and an actor's recursive grant narrowed by JWT.
- Cover a three-level tree, slow and empty siblings, inherited resources,
  hidden bindings, already-disconnected rows and multiple pages of results.
  Inspect timestamps, soft deletes and committed change events.
- Test duplicate requests, overlapping subtrees, expired deadlines, delayed
  or reordered events, missed starts, worker replay, force failures and stale
  work after path reuse.
- Deploy schema and creation guards to all writers and register the worker
  before enabling DELETE. Cover both API surfaces, Swagger and the existing
  [Terraform client](https://github.com/rmorlok/authproxy/blob/2f0e1287/terraform/provider/internal/client/namespaces.go#L68-L70).
  Document that acceptance precedes completion.
