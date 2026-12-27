---
title: Destroying connectors and namespaces
description: Proposed workflow-backed actions for retiring connectors and recursively soft-deleting namespace trees, with task polling and bounded cleanup.
pagefind: false
banner:
  content: Proposed implementation contract. Neither _destroy action has shipped.
---

Both actions start a durable workflow and return a task the caller can poll.
The workflow makes the first change to the resource. If the service cannot
start a workflow, there is no partially marked subtree to recover. A successful
HTTP response means the task exists. **Writes stop when the first activity
commits.** A write that wins that race must be included in cleanup.

A connector destroy disconnects its connections, archives every generation
and soft-deletes the connector and its generations. A namespace destroy
applies that same connector workflow alongside the other cleanup policies.
It marks the full subtree together and completes each branch as soon as its
resources and descendants are gone.

## Actions and task polling

Expose both actions on the API and Admin API. Replace the connector
`_archive` action. Leave `_disconnectAll` available for operators who want
to remove connections and retain the connector. The namespace action is the
only proposed namespace removal route.

| POST route | Action kind | Required verb | Workflow |
| --- | --- | --- | --- |
| `/api/v1/connectors/{id}/_destroy` | `ConnectorDestroy` | `connectors:destroy` | `core.connector.destroy.v1` |
| `/api/v1/namespaces/{path}/_destroy` | `NamespaceDestroy` | `namespaces:destroy` | `core.namespace.destroy.v1` |

Follow the [connector lifecycle action format](/operations/connector-lifecycle/).
For example, send this body to `POST /api/v1/namespaces/root.foo/_destroy`.

```json
{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "NamespaceDestroy",
  "metadata": {
    "target": {
      "apiVersion": "authproxy.net/v1alpha1",
      "kind": "Namespace",
      "id": "root.foo"
    }
  },
  "spec": { "timeoutSeconds": 600 }
}
```

Require the target ID to match the URL. Use the full path for a Namespace
and the logical ID for a Connector. Reject a generation, mismatched kind or
invalid target with `400`. Accept an optional positive `spec.timeoutSeconds`
with a default of 600. Reject invalid or overflowing durations.

1. Validate the request, permissions and current scope without changing
   resource state. Return `403` on denial, `404` for an authorized missing
   or soft-deleted target and `409` for a protected target or conflicting
   operation.
2. Start the workflow directly through the workflow client. On a confirmed
   start failure, return an error. On success, return `200 OK` with the
   action target, spec and `status.taskId`. Follow the
   [existing task response](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/routes/connectors.go#L888-L925)
   and bind the encrypted token to the requesting actor.
3. Poll `GET /api/v1/tasks/{taskId}` on the same service. Show
   `status.state` as `active`, `completed` or `failed`. Only report completion
   after the final soft delete commits. A failed task requires inspection.
   The polling actor must remain able to authenticate throughout cleanup.
   Wire the [task route](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/routes/tasks.go)
   into the Admin API as well as the API.

Use stable instance IDs `core.connector.destroy.v1:<id>` and
`core.namespace.destroy.v1:<pathDigest>`. Use the hex SHA-256 digest of
the canonical, case-sensitive path to stay within the
[128-character instance ID limit](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/workflows/migrations/postgres/000001_initial.up.sql#L3-L8).
Keep the full path in the workflow input.

Task tokens identify a specific execution.
Serialize concurrent starts for the same target and add a way to look up the
active execution. Verify it still targets the same resource before joining.
A freshly authorized retry can then get a token bound to its own caller
for the same execution, including after a lost response.
Keep the original input and deadline. Never hand another actor's token to a
caller. A deterministic instance name alone cannot recover an execution ID.
Keep each action on one execution while polling treats continuation as completion.

## Destroy a connector

The [current archive workflow](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/core/workflow_archive_connector.go)
leaves archived connectors readable. The new workflow owns the entire
lifecycle for both direct requests and namespace cleanup.

1. **Prepare generations.** Lock the logical connector and transition its
   [lifecycle state](/reference/api/#connector-lifecycle-and-release-state)
   from `draft`, `active` or `archived` to `destroying`. Archive drafts and
   demote the primary to `active` if present. Keep the connector in
   `destroying` through these release changes and record one State change
   in this transaction. Under the same lock, reject connection creation
   (including pinned generations), generation creation, promotion, restore
   and force-state for `destroying` or `destroyed` connectors. This prevents
   later writes from reopening a connector after preparation releases its
   lock. Keep existing definitions available to disconnect workflows.
2. **Disconnect and wait.** Start or observe
   [disconnect-all](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/core/workflow_disconnect_connector_connections.go)
   and await its per-connection work within the remaining budget. Bound the
   entire wait from the parent, including discovery and cancellation. Recheck
   all live connections by connector ID across generations and namespaces.
   The current scan skips disconnected rows that still lack `deleted_at`.
   Finish those locally. Use
   [DeleteConnection](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/database/connection.go#L406-L457)
   to retire active credentials and OAuth tokens in the same transaction.
3. **Archive and soft-delete.** Archive every remaining generation. In the
   final transaction lock the connector, verify all generations are archived
   and no live connection remains, then use the
   [DeleteConnector](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/database/connector_generation.go#L513-L554)
   write path. Extract a helper that shares the verification transaction.
   Set the logical connector's state to `destroyed` and write `deleted_at`
   on it and all its live generations together. Record one connector Deleted change. A blocker
   sends the workflow back to cleanup. Retrying a committed delete succeeds
   without moving timestamps or duplicating events.

Register new `core.connector.destroy.*.v1` activities for preparation,
verification and finalization. Rename the starter, interfaces, action types
and clients to `DestroyConnector` or their language equivalent. Keep the
`archived` generation state. Follow the
[workflow versioning rules](/development/workflows/) and retain the original
`core.connector.archive.v1` and its activities for replay until safe retirement.
An archive accepted before upgrade must finish with its original semantics.
Remove the old public action without redirecting it to destruction. Require
an explicit destroy grant in place of archive-only access.

## Authorize a namespace subtree

**Protect `root` unconditionally**, including for callers with wildcard grants.
Reject a subtree still required by a configured actor or rate limit. Startup
[namespace provisioning](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/core/service_migration.go)
requires those paths to be active. Remove those configuration entries first.

| Target | Effective `namespaces:destroy` scope |
| --- | --- |
| `root.foo` with no live descendant paths | An exact grant on `root.foo` suffices |
| `root.foo` with descendants | Recursive coverage such as `root.foo.**` or `root.**` |

Use [effective grants](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/apauth/core/resource_grants.go)
after intersecting actor permissions with JWT restrictions. Honor resource ID
limits using each namespace's full path. The verb authorizes cleanup of owned
resources in that subtree, including child connector destruction. Separate
resource verbs are unnecessary for the cascade.

Check the complete scope even if a caller cannot list all children. Include
hidden and destroying paths and live resource owners without a namespace row.
Assign such resources to the nearest stored ancestor during cleanup. An
unrepresented descendant also requires recursive authorization. Avoid
disclosing hidden paths in errors.

Pass the target's original identity (path and stored creation timestamp),
the minimal effective grant constraints and the deadline to the workflow.
Keep credentials and raw JWTs out of history. The first activity must repeat
the scope and configuration checks under lock. For example, if an exact
grant authorized a leaf and a child appears before preparation, the task
fails with no state change. A recursive grant covering that child lets the
workflow include it. Cleanup can continue after the requesting actor is deleted.

## Mark the subtree in the first activity

Use `core.namespace.destroy.prepare.v1` for the first database transaction.
Workflow history owns execution identity, target and timeout. The namespace
rows use the existing `active → destroying → destroyed` lifecycle, with no
`deletion_id`, `deletion_root` or `deletion_deadline` columns.

1. Lock the live ancestors in root-to-leaf order and the target for write.
   After acquiring the target lock, issue a fresh query so a child committed
   while waiting participates in both validation and marking. Check the
   original target identity before mutating a possibly reused path.
2. Select the target and literal dot-delimited descendants with
   `namespaceMatcherCondition` and the recursive suffix. A raw `LIKE`
   prefix can match siblings because names allow underscores and SQLite
   folds case. Revalidate the unfiltered scope and reject conflicting work.
3. In `transactionWithResourceChanges`, move all affected active rows to
   `destroying`, leave `deleted_at` empty and record one State change per
   changed path. Roll back the entire transition on failure. Retrying the
   same preparation after commit must preserve timestamps and events.

One execution covers all nested namespaces. Independent branches can run
concurrently. For a **different** overlapping root, reject the request with
`409` if an ancestor or descendant is already destroying. If two starts
race, the first preparation transaction wins and the other task fails
without changing rows. Retry the larger request when the smaller one finishes.
This keeps the existing execution's deadline and avoids competing owners.
Exact repeats join the active execution after authorization.

### Prevent new resources

Every create, restore or move into the subtree checks the destination
namespace and its ancestors in the **same transaction as the write**.
Share-lock the relevant chain on PostgreSQL. On SQLite acquire the writer
lock before reading, as in
[ToolSet generation writes](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/database/tool_set_generation.go#L156-L186).
Once preparation commits, reject conflicting writes with `409`.

Cover explicit and implicit namespace creation, apply, authentication
upserts, generation creation, bindings, inventory, notifications and key
rotation. Use the transactional Created record as a backstop. Guard support
rows that have no such event explicitly. Permit cleanup, state transitions
and revocation. Reserve deleted paths until purge removes their tombstones.
Before destructive writes, check the locked original root and branch identity
and state so delayed work cannot affect a replacement tree.

## Coordinate cleanup and events

```mermaid
flowchart TD
  A["POST namespace destroy"] --> B["Start workflow and return task"]
  B --> C["Recheck scope and mark subtree atomically"]
  C --> D["Process eligible leaves"]
  D --> E["Await connector destroy and connection disconnect"]
  E --> F["Verify live resources and descendants"]
  D --> F
  E --> G["Subscribers retire bindings and generated Tools"]
  G --> F
  F -->|"Work remains"| H["Recheck or repair"]
  H --> F
  C -->|"Deadline expires"| I["Force remaining local cleanup"]
  I --> F
  F -->|"Clear"| J["Soft-delete this namespace"]
  J -->|"Parent ready"| D
  J -->|"Root finished"| K["Complete task"]
```

The workflow owns ordering, timeout and completion. The
[resource change relay](/development/design/resource-change-events/) continues
to deliver committed changes to independent subscribers. Publishing an event
only confirms enqueueing. The parent verifies database state even if events
are delayed, merged, replayed or never needed for an empty branch. There is
no namespace State subscriber or outbox sweeper responsible for starting
destruction.

Process leaves with no live descendants first. For example, if cleanup in
`root.foo.eu` is slow, `root.foo.us` can finish first. Both have to finish
before `root.foo`. Limit concurrent branches and child workflows. Use
key-based pagination over shrinking sets, revisiting newly eligible parents.
Keep registry lookup and database access in activities and return stable,
ordered work items for deterministic replay.

| Cleanup owner | Normal behavior |
| --- | --- |
| Connector | Start or observe the same connector destroy workflow for each owned connector and await its terminal soft delete. The namespace workflow verifies the result. |
| Connection | Disconnect a leaf's connections to ancestor connectors individually, preserving inherited connectors. Avoid racing a connector's disconnect-all. Check disconnected rows and dependent credentials too. |
| ToolSet and Tool | Delete standalone Tools and owned ToolSets and generations. Reuse the [binding subscriber](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/core/task_cleanup_toolset_bindings.go) for generated Tools and bindings, including inherited ToolSets. Check underlying rows even if joins hide them. |
| Actor, rate limit and notification | Soft-delete by owning namespace. Preserve inherited rules. Include notifications even though they are outside the canonical catalogue. |
| Key | Keep keys available through descendant cleanup and revocation. Retire owned keys and data encryption keys last. Preserve global and inherited keys. |

### Register cleanup policies

Keep an explicit registry in `internal/core`. Each policy declares its kind,
phase and normal owner. `Reconcile` performs one idempotent batch or returns
child workflow requests. Subscriber-owned work may omit it. Require
`Remaining` for live-row checks inside the finalization transaction and
`Force` for local cleanup independent of providers and event delivery.

Check the [resource catalogue](https://github.com/rmorlok/authproxy/blob/d374ca06/internal/schema/registry/resources.go)
with `NewResourceScheme().RegisteredGVKs()` and `Lookup` to exclude lists.
Fail CI and startup on missing or duplicate policies, including Namespace.
Require a cleanup owner or an explicit retention decision for every table
with a namespace or soft-delete column. Preserve immutable revisions, audit
history, events, request logs, metrics and workflow history under their
existing retention rules.

### Verify completion and handle timeouts

Lock each namespace and recheck identity and `destroying` state. Verify no
live descendants and run all `Remaining` checks in the same transaction.
Only then write `state = destroyed`, `deleted_at` and `updated_at` together,
recording State and Deleted in one change. Preserve timestamps on retry.
GET and list expose `destroying` until this commit, then GET returns `404`
and lists omit the resource.

Use one absolute deadline per request, computed at start and persisted in
workflow input. Queue delays, retries and restarts consume the same budget.
Give new child workflows only the remaining time with a small reserve.
Use a durable timer to bound discovery, child waits and subscriber repair.
Recheck progress with bounded backoff. At expiry, stop waiting, cancel
only work this execution owns and rescan every unfinished branch, including
work never scheduled. Always complete authorization and preparation before
forcing anything.

Run local cleanup in dependency order and repeat the same final checks.
Use the same connector finalizer for forced and normal cleanup. Record the
usual changes. A database failure leaves the resource visible and the
workflow retrying. Report failed remote revocations separately from forced
local deletion, with counts by kind and workflow execution ID.

After worker restart, resume from durable history. If execution fails
terminally after preparation, report a failed task and alert on stuck
resources. Require explicit, reauthorized recovery against the same target
and original deadline. A bare `destroying` row or a late event never grants
permission to start work. Flag legacy rows with no matching history for repair.

## Verification and rollout

- Test on SQLite and PostgreSQL. Race starts and writes, including a new
  child after authorization, a pinned connector generation and a restore.
  Cover denied and hidden paths, literal siblings, missing namespace rows,
  rollback, retries, overlapping requests and path reuse.
- Exercise real workers, polling on both API surfaces, actor isolation,
  slow and empty siblings, multi-page scans, delayed subscribers, failed
  child workflows, replay, timeouts and a crash after a committed activity.
  Verify tombstones, retained history and exactly-once resource changes.
- Deploy writer guards and compatible workers before exposing either action.
  Update Swagger, schemas, the [permission matrix](/security/permission-resources-and-verbs/)
  and lifecycle documentation with the respective routes. Communicate the
  breaking connector change and migrate grants, SDKs and the Admin UI.
- Switch Terraform from [generation-by-generation archival](https://github.com/rmorlok/authproxy/blob/d374ca06/terraform/provider/internal/resources/connector.go)
  and [namespace DELETE](https://github.com/rmorlok/authproxy/blob/d374ca06/terraform/provider/internal/client/namespaces.go)
  to the actions. Poll to completion before removing state. Distinguish an
  already absent target from an unavailable route or missing task.
