---
title: Resource change events
description: Design for a registry of resource change subscribers and a transactional outbox that delivers changes durably, so dependent resources stop calling each other directly.
pagefind: false
banner:
  content: Proposed implementation contract — this page specifies a target design, not currently shipped behavior.
---

AuthProxy has resources whose state depends on other resources. A ToolSet's
bindings depend on connection labels and states. A connection's materialized
labels depend on its namespace and connector. Today each dependency is a
direct call: the resource that changed builds and queues the dependent's task.
This design replaces those calls with published **resource changes** that
dependents subscribe to. It then records those changes in a **transactional
outbox**, so that a committed change can't lose its follow-up work.

## Problem

### Producers know their consumers

[PR #1092](https://github.com/rmorlok/authproxy/pull/1092) makes ToolSets
follow connection changes. To do that, three connection code paths call a
ToolSet function:

- `CreateConnection` after the connection row is written
- `connection.SetState` after any state change
- `UpdateConnection` after a label change

Each new resource that cares about connections would add another call at
each of these sites. Deletion cleanup for ToolSets, which is still open under
#953, would add more. Connection code would then change whenever any other
resource's needs change.

The same pattern existed for label propagation:
`enqueueNamespaceLabelPropagation` and `enqueueConnectorLabelPropagation`
queued `database/tasks` work from core whenever a parent's labels changed.
They were replaced by subscribers in #1162; see "As built" below.

Test setup pays for it too. In #1092, 4 of 12 files only teach strict asynq
mocks to accept the new task type, because every test that creates or changes
a connection now queues ToolSet work.

### Follow-up work can be lost

Every one of these calls queues work only after the change has committed, and
logs a failure without returning it. A Redis outage, a crash between the
commit and the queue write, or a bug that skips the call leaves the dependent
resource stale until a periodic sweep notices it:

- ToolSets rely on an hourly sweep (`core:sweep_toolsets`) to repair missed
  connection events.
- Label propagation relies on the daily carry-forward consistency check.

Some changes can't raise an event at all. When a namespace or connector
relabel is copied to its connections, the copying runs in
`internal/database` (`recomputeConnectionLabelsTx`). The database layer can't
import core, so it has no way to tell ToolSets that a connection's effective
labels changed. Those changes wait for the hourly sweep.

## Goals

- A resource that changes says only **what** changed. It doesn't know who
  depends on it.
- A dependent declares its interest in one place, with its own retries and
  its own repair sweep.
- A change that commits is always delivered to its subscribers at least once,
  including changes made inside the database layer.
- Delivery latency stays close to today's direct queueing.
- Works the same on SQLite and PostgreSQL.

Non-goals:

- Ordered delivery or delivery of the changed values. Subscribers read current
  state.
- A public or external event stream. This is internal plumbing; webhooks for
  host applications would be a separate design.
- Replacing asynq. Subscribers still run as asynq tasks.

## Design overview

```mermaid
flowchart LR
  W["Write in internal/database"] -->|"same transaction"| O[("resource_changes")]
  O -->|"claim batch"| R["Relay loop (one worker, holds lock)"]
  R -->|"one task per interested subscriber"| Q["asynq"]
  Q --> S1["ToolSet subscriber"]
  Q --> S2["Future subscribers"]
  C["Periodic sweeps"] -.->|"repair"| S1
```

The design has two parts that can ship separately:

1. **Registry** (phase 1). Core gets a `ResourceChange` type, a
   `ChangeSubscriber` interface, and a registry. Producers call
   `Publish`, which queues one task per interested subscriber after the
   commit, the same delivery as today. This removes the coupling but not the
   loss.
2. **Outbox** (phase 2). The database layer writes a row for each change in
   the same transaction as the change. A single long-running relay loop in
   the worker reads those rows and dispatches them through the same registry. Subscribers don't change; only
   how changes reach them does.

## Change model

A change says that a resource changed and which aspects of it changed. It
deliberately doesn't carry the new values.

```go
// ResourceChange says that one resource changed. It identifies the resource
// and the aspects that changed; subscribers read current state themselves.
type ResourceChange struct {
    Kind      ResourceKind  // actor, connection, connector, key, namespace, rate_limit, tool, toolset
    Id        apid.ID       // zero for kinds keyed by path, such as namespaces
    Namespace string        // the resource's namespace, or its path for a namespace
    Aspects   ChangeAspects // bitmask of what changed
}

type ChangeAspects uint32

const (
    AspectCreated ChangeAspects = 1 << iota
    AspectState                 // lifecycle or status changed
    AspectLabels                // effective labels changed, including inherited ones
    AspectSpec                  // user-editable definition changed, including the name
    AspectDeleted               // soft-deleted
    AspectAnnotations           // annotations changed
    AspectMembership            // a connection gained or lost a ToolSet binding
)
```

Carrying only identity and aspects has three consequences that the rest of
the design relies on:

- **Changes can be merged.** Several changes to one resource collapse into one
  by OR-ing their aspects. A namespace relabel that touches a connection three
  times dispatches once.
- **Order doesn't matter.** A subscriber always reads the latest state, so it
  doesn't matter which of two changes arrives first.
- **Duplicates are harmless.** Subscribers must already be idempotent, as the
  ToolSet passes are. At-least-once delivery is enough.

`AspectLabels` means the **effective** labels changed, so the label copying in
`internal/database` records it when inherited labels change. A user label
edit that leaves the effective labels unchanged records nothing.

## Subscribers and the registry

```go
// ChangeSubscriber is a resource or feature that keeps derived state in step
// with other resources. Implementations must be idempotent and must read
// current state when handling a change.
type ChangeSubscriber interface {
    // Name is stable and unique. It becomes the subscriber's asynq task type,
    // core:resource_change:<name>, so renaming it strands queued tasks.
    Name() string

    // Interested reports whether a change needs this subscriber's attention.
    // It is evaluated by the dispatcher and must not do I/O.
    Interested(c ResourceChange) bool

    // Handle does the follow-up work for one change. Returning an error lets
    // asynq retry; returning an error wrapping asynq.SkipRetry drops it.
    Handle(ctx context.Context, c ResourceChange) error
}

// ChangeSweeper is optionally implemented by subscribers that can repair
// everything they derive. The registry schedules it as a periodic task.
type ChangeSweeper interface {
    SweepCronspec() string
    Sweep(ctx context.Context) error
}
```

The registry lives in `internal/core`:

```go
type changeRegistry struct {
    subscribers []ChangeSubscriber
}

func (r *changeRegistry) Register(s ChangeSubscriber)

// Publish is the phase 1 delivery: queue one task per interested subscriber.
// It is called after the change commits and logs failures, as the direct calls
// do today. In phase 2 it is removed from producers; see Outbox.
func (s *service) publishChange(ctx context.Context, c ResourceChange)
```

- **Registration is explicit.** All subscribers are registered in one
  function next to `RegisterTasks`, never through `init()`, so a reader can
  find every dependency on a resource kind in one place.
- **Task wiring is generated.** The registry adds each subscriber's handler to
  the asynq mux in `RegisterTasks`, and each sweeper's periodic task to
  `GetCronTasks`.
- **One task per subscriber.** A slow or failing subscriber retries on its own
  and can't hold up another subscriber's work.
- **Payload.** The task payload is the JSON form of `ResourceChange`.

The first subscriber is ToolSets. It is interested in connection changes with
`AspectCreated`, `AspectState`, `AspectLabels` or `AspectDeleted`, its handler
is the existing per-connection pass (`reconcileConnectionToolSets`), and its
sweeper is the existing `core:sweep_toolsets`. The three call sites in #1092
become `publishChange` calls that name only the connection.

As built (#1158), the subscriber is named `toolsets`, so its change tasks are
`core:resource_change:toolsets` and its sweep is
`core:resource_change_sweep:toolsets`. The #1092 task types,
`core:reconcile_connection_toolsets` and `core:sweep_toolsets`, are removed
rather than kept for queued tasks; a task of either type left in the queue
at upgrade fails as unhandled, and the next sweep repairs what it would have
done. In core, `ResourceChange` is the same type the database records in the outbox,
so the relay can hand claimed rows to subscribers unchanged.

Test setup gets simpler. Tests stop mocking each subscriber's task type and
instead replace the registry with a recorder, then assert which changes were
published.

## Outbox

Phase 2 moves the record of a change into the database transaction that makes
the change.

### Table

Both migrations are added together, following the
`000026_create_task_checkpoints` pair.

```sql
-- SQLite; PostgreSQL uses bigserial for id and timestamptz for timestamps.
create table resource_changes (
  id            integer primary key autoincrement,
  resource_kind text not null,
  resource_id   text not null default '',
  namespace     text not null,
  aspects       integer not null,
  actor_id      text,
  created_at    timestamp not null,
  claimed_until timestamp,
  claim_token   text,
  published_at  timestamp
);

create index idx_resource_changes_pending
  on resource_changes (published_at, claimed_until, id);
create index idx_resource_changes_published_at
  on resource_changes (published_at);
```

- `actor_id` is the actor whose request made the change, read from the
  write's context, or NULL for background writes such as label propagation.
  It was added in a later migration (#1177). It is for logging, telemetry
  and audit only: subscribers still read current state and never decide
  anything based on who made the change.
- `id` gives a rough order for claiming but is never used as a high-water
  mark. On PostgreSQL a lower id can commit after a higher one, so the relay
  selects by `published_at is null` and never by "ids after N".
- `claimed_until` and `claim_token` are a lease, so several worker replicas
  can relay without double-claiming and a crashed relay's rows become
  claimable again.
- Published rows are kept briefly for debugging and then purged.

### Recording a change

The database layer gets one internal helper and no public write API:

```go
// recordResourceChange appends a change to the outbox inside tx. Callers use
// it in every write that changes an aspect some subscriber watches.
func (s *service) recordResourceChange(ctx context.Context, tx *sql.Tx, c ResourceChangeRecord) error
```

The first set of writes to record, all for connections:

| Write | Aspects | Change needed |
|---|---|---|
| `CreateConnection` | created, labels | add the record to the existing insert |
| `SetConnectionState` | state | wrap the single `UPDATE` in a transaction |
| `UpdateConnectionLabels`, `PutConnectionLabels`, `DeleteConnectionLabels` | labels | record only when effective labels differ |
| `UpdateConnectionForGenerationMigration` | labels | migration hooks and the new connector generation can change labels |
| `recomputeConnectionLabelsTx` | labels | record only when the row was corrected |
| `DeleteConnection` | deleted | add the record to the existing soft-delete update |

Writes for other kinds are added when a subscriber needs them. A write that
forgets to record is the main new way to miss a change, so:

- Recording goes into shared write helpers where one exists, such as
  `writeRecomputedLabels`, so that new callers record automatically.
- A database test per watched kind exercises each write method and asserts the
  change it recorded, on both providers.
- The subscriber's sweep stays as the backstop for anything still missed.

### Relay

The relay is a long-running loop, not a scheduled task. Core implements it as
a `changeRelay` with a `Run(ctx)` method that drains the outbox. The worker
service owns its lifecycle, as it does for the scheduler in
`internal/service/worker/scheduler.go`:

- **One relay at a time.** Every worker tries to take the Redis lock
  `worker:resource_change_relay`. The holder runs the relay under
  `apredis.RunWithMutex`, which renews the lease (30 seconds) while the loop
  runs and cancels the loop's context if a renewal fails. Workers without the
  lock retry every half lease, so a crashed holder is replaced within one
  lease.
- **Health.** The worker reports whether it holds the relay lock and whether
  the relay is running, the same way it reports scheduler ownership.
- **Shutdown.** On `SIGTERM` the loop finishes or abandons its current batch
  within a short bound, then releases the lock so another worker takes over
  without waiting for the lease.

The loop waits for a wake-up signal or a 1-second poll interval, whichever
comes first, and then drains: it repeats these steps until a claim returns no
rows.

1. **Claim** a batch under a row lease (1 minute), using a fresh claim token:

   ```sql
   update resource_changes
      set claimed_until = :now + :lease, claim_token = :token
    where id in (
      select id from resource_changes
       where published_at is null
         and (claimed_until is null or claimed_until < :now)
       order by id
       limit :batch
    )
   returning id, resource_kind, resource_id, namespace, aspects;
   ```

   Only the lock holder claims, so claims don't compete. The row lease and
   claim token cover the moment a lock changes hands: a relay that lost its
   lock mid-batch can't mark rows that a new holder has since claimed, and
   the new holder can't claim rows the old one still holds until their lease
   expires.
2. **Merge** rows for the same resource within the batch by OR-ing their
   aspects.
3. **Dispatch** each merged change to every interested subscriber. Each task
   gets the ID `rc:<highest row id>:<subscriber>` and short asynq
   retention, so a second dispatch of the same batch is rejected as a
   duplicate (`asynq.ErrTaskIDConflict`, treated as success) and not queued
   again.
4. **Mark** the batch published, but only rows that still carry this claim
   token. If any dispatch failed, the batch isn't marked. Its row lease
   expires, the batch is claimed again, and subscribers that already received
   it are deduplicated by task ID.

A database or Redis error doesn't end the loop or release the lock. The loop
backs off exponentially, up to 30 seconds, and tries again.

The database interface gains the relay's operations:

```go
ClaimResourceChanges(ctx context.Context, limit int, lease time.Duration) (ResourceChangeClaim, error)
MarkResourceChangesPublished(ctx context.Context, claim ResourceChangeClaim) error
PurgePublishedResourceChanges(ctx context.Context, before time.Time) (int64, error)
CountPendingResourceChanges(ctx context.Context) (count int64, oldest time.Time, err error)
```

A daily scheduled task purges rows published more than 24 hours ago.

### Wake-up signal

The 1-second poll bounds latency on its own. To deliver sooner, a write that
recorded a change sends a wake-up after its transaction commits: a Redis
pub/sub message on `resource_changes:wake`, which the relay subscribes to.

- **Sending.** The database layer doesn't depend on Redis. It accepts an
  injected `func()` that it calls after committing any transaction that
  recorded a change, and the service wiring supplies one that publishes the
  message. Changes recorded inside worker tasks, such as label propagation,
  wake the relay the same way.
- **Losing it is harmless.** Pub/sub messages aren't stored, so a wake-up sent
  while no relay is subscribed, such as during a lock handover, is dropped.
  The next poll picks the rows up.
- **Bursts.** Several wake-ups during a drain cause at most one more drain,
  which ends at the first empty claim.

### Phase 2 cutover

When the outbox ships, producers stop calling `publishChange`, because the
database now records each change. `publishChange` remains only for changes
that are not database writes, if any appear. Subscribers and their tests don't
change.

With the outbox in place:

- Inherited label changes reach ToolSets directly through
  `recomputeConnectionLabelsTx`.
- The ToolSet sweep only guards against bugs, so its cadence can drop from
  hourly to daily.

### As built

The relay and cutover landed in #1161:

- **Relay.** `changeRelay` lives in `internal/core/resource_change_relay.go`,
  and the worker runs it through `RunResourceChangeRelay` on the core
  interface. The lock and lifecycle are in
  `internal/service/worker/relay.go`. The worker health response reports
  `isResourceChangeRelay`.
- **Merging and actors.** Claimed rows are merged by kind, id and namespace.
  The merged change carries the newest row's actor, or the most recent earlier
  actor when the newest row has none.
- **Wake-ups.** The core service installs the committed hook in every
  process. It publishes in the background with a one-second timeout, and
  skips a wake-up while one is already in flight, so a burst of commits sends
  one message.
- **Cutover.** `publishChange` was removed rather than kept, because no
  producer needs it: every change is now a database write that records
  itself. A change that isn't a database write can bring it back.
- **Purge.** The daily `database:purge_published_resource_changes` task
  deletes rows published more than 24 hours ago.
- **Metrics and tracing** are in `internal/core/resource_change_telemetry.go`.
  - **Backlog gauges.** Only the process running the relay reports them,
    registering a callback when the relay starts and removing it when it
    stops, so the gauges aren't repeated by every worker.
  - **Dispatch counter.** Besides the subscriber, it carries the change's kind
    and a result of `queued`, `deduplicated` or `failed`. Both are bounded
    sets.
  - **Drain spans.** A drain's span starts at its first non-empty claim, so
    idle polls emit no spans.
  - **Trace context.** Asynq tasks have no headers, so the drain's trace
    context travels in the task payload's `traceContext` field. The
    subscriber task opens a delivery span that is a child of the drain and
    links to asynq's own task span.

Label propagation moved onto subscribers in #1162:

- **Recording.** Namespace and connector label writes, renames, connector
  generation upserts, and the label recomputes that propagation and the daily
  consistency check run, record a labels change when the effective labels
  change. Namespace changes have an empty resource id and carry their own
  path as the namespace.
- **Subscribers.** `namespace_labels` and `connector_labels` live in
  `internal/core/resource_change_labels.go`. `enqueueNamespaceLabelPropagation`,
  `enqueueConnectorLabelPropagation` and the
  `database:propagate_namespace_labels` and
  `database:propagate_connector_labels` tasks were removed.
- **One level per task.** The namespace subscriber calls
  `RefreshNamespaceLabelsCarryForwardLevel`, which refreshes the namespace's
  own resources and recomputes its direct children. Each child that changes
  records its own change, so the walk continues through the outbox and a
  failure retries only its level. A recursive walk would also have been
  repeated by every child's change.
- **No sweeps.** Neither subscriber implements `ChangeSweeper`; the existing
  daily `database:reconcile_carry_forward_labels` task is the backstop.

Every resource records its changes, subscribed or not:

- **All kinds.** Actors, keys, rate limits and Tools got kinds of their own,
  joining connections, connectors, namespaces and ToolSets. Every write to any
  of them records a change, so a future subscriber doesn't have to retrofit
  recording first. `ResourceChangeKindUntracked` was removed.
- **One vocabulary.** Every kind records the same aspects for the same kinds
  of write: created and labels on create, state for lifecycle and status
  changes, spec for definition changes and renames, labels, the new
  annotations aspect, and deleted. Writes that change nothing record nothing,
  and storage bookkeeping such as re-encryption isn't a change.
- **Supporting rows.** Generations, bindings and other rows that only support
  a resource aren't resources. A connector or ToolSet generation's state change
  is recorded as its parent's state change, a draft edit as its parent's spec
  change, and installing or retiring a binding's inventory records each Tool's
  change.
- **Shared helpers.** `writeRecomputedLabels` now records for every
  carry-forward refresh. `setStateAndRecord`, `updateLiveRowAndRecord`,
  `updateAndRecordEach` and `resourceChangeRecorderForTx` cover the remaining
  write shapes.
- **Enforcement.** `internal/database/AGENTS.md` states the rule for new
  resources, and `TestEveryResourceKindRecordsChanges` covers every kind's
  writes on both providers.

ToolSet writes moved onto the outbox too:

- **No direct triggers.** ToolSet create, update and publication no longer
  queue `core:reconcile_toolset` after their commits. The `toolsets`
  subscriber is also interested in ToolSet changes with `AspectCreated`,
  `AspectSpec` or `AspectState`, and runs that ToolSet's pass
  (`reconcileToolSet`). `enqueueToolSetReconcile` was removed. The sweep and
  connector migration still queue `core:reconcile_toolset`.
- **Spec is broad.** The database records a selector change, a rename and a
  draft edit all as `AspectSpec`, so renames and draft edits also run a pass
  that changes nothing. The pass is idempotent, so this only costs reads.
- **One release write.** A pass can run after any commit, so a patch's
  selector change, draft write and publication must not commit separately.
  Committed apart, a pass between them could install the outgoing primary
  under the new selector, or the new primary under the old one, and binding
  pins would keep either. `WriteToolSetRelease` applies the selector revision
  check, the selector, the draft write and the publication in one transaction
  and records one change with `AspectSpec`, `AspectState` or both. A stale
  selector or draft revision rolls back every part. Validation, compilation
  and encryption happen before the transaction opens. `CreateToolSet` and the
  generation endpoints use the same write, so a draft and its publication also
  commit together.

Binding membership records a change as well:

- **A membership aspect.** Creating a binding and removing one each record
  the new `AspectMembership` on the binding's connection, in the same
  transaction. Installs and retirements already record each Tool's change, so
  a pending binding without Tools was the only binding change nothing
  recorded. The aspect doesn't say which ToolSet or whether a binding was
  added or removed; subscribers read the connection's current bindings.
- **Why not State.** The `toolsets` subscriber reconciles on connection
  `AspectState`, and its own passes create and remove bindings. Recorded as
  State, each binding would queue a connection pass over every ToolSet that
  could select the connection, and that pass would race the first one to
  install the primary. The subscriber ignores `AspectMembership`, so passes
  don't trigger more passes.
- **Why the connection.** Bindings are listed under their connection.
  Recorded on the ToolSet, a large ToolSet's first pass would record one
  change per connection on a kind the subscriber does reconcile.
- **Deleted connections.** Cleanup records the removal on the deleted
  connection too, after its `AspectDeleted` change.

## Failure behavior

| Failure | Result |
|---|---|
| Redis unavailable when a change commits | The row waits in the outbox; the relay dispatches it once Redis is back. |
| Relay holder crashes | Another worker takes the lock within one lock lease (30 seconds). Rows the crashed relay had claimed become claimable when their row lease expires. |
| Relay crashes after dispatch, before marking | The row lease expires, the batch is claimed again, and task IDs deduplicate subscribers that already got it. |
| Relay loses its lock mid-batch | Its context is cancelled and it stops. The claim token stops it marking rows a new holder claimed, and task IDs deduplicate anything it already dispatched. |
| Wake-up signal is lost | The next 1-second poll picks the rows up. |
| A subscriber keeps failing | Only that subscriber's task retries and is eventually archived; its sweep repairs it later. Other subscribers are unaffected. |
| A write path doesn't record its change | The subscriber's sweep repairs it on its next run. The per-kind recording tests are meant to catch this before it ships. |
| Outbox backlog grows | The pending-count metric and oldest-pending age show it; see Observability. |

## Observability

- **Metrics:** a gauge for pending outbox rows and the age of the oldest
  pending row, from `CountPendingResourceChanges`, plus counters for
  dispatched and deduplicated tasks per subscriber. Subscriber names are the
  only metric dimension, which keeps cardinality bounded.
- **Relay ownership:** which worker holds the relay lock, through the worker
  health check and a log line on each acquire, loss and release.
- **Logs:** each drain logs how many rows it claimed, merged and dispatched.
  An idle poll that claims nothing logs nothing.
- **Tracing:** each drain is a span. The relay isn't an asynq task, so it
  starts its own span, and the tasks it queues carry that trace context into
  the subscribers.

## Alternatives considered

- **Keep direct calls.** Simple, but each new dependency edits every producer,
  and lost work still waits for a sweep.
- **In-process event bus.** Removes the coupling but loses events on a crash,
  and the database layer still can't publish.
- **Redis streams or asynq alone.** Not part of the database transaction, so a
  commit can still happen without its event.
- **PostgreSQL `LISTEN/NOTIFY` or logical replication.** PostgreSQL only, and
  `NOTIFY` isn't durable. SQLite must keep working.
- **Scheduled asynq task every few seconds** to relay the outbox. It reuses
  asynq's retries, timeouts and telemetry, but runs about 17,000 times a day
  even when nothing changed, needs `asynq.Unique` so runs don't overlap, and
  needs a separate "drain now" task to beat its polling interval. The loop is
  nearly free when idle and wakes immediately.
- **Carry new values in the change.** Would allow subscribers to skip a read,
  but would forbid merging and make ordering matter. Reading current state is
  cheap here.

## Implementation plan

Each phase is one or two pull requests of about ten significant files.

1. **Registry.** Add `ResourceChange`, `ChangeSubscriber`, `ChangeSweeper`
   and the registry. Move the ToolSet connection triggers from #1092 and
   the ToolSet sweep onto it. Replace the per-task-type mock allowances in
   tests with a change recorder.
2. **Outbox storage.** Add the `resource_changes` migrations for both
   databases, `recordResourceChange`, the claim, mark, purge and count
   operations, and their tests on both providers.
3. **Recording connection changes.** Record changes in the connection writes
   listed above, including wrapping `SetConnectionState` in a transaction and
   recording from `recomputeConnectionLabelsTx`. Add the per-kind recording
   test.
4. **Relay and cutover.** Add the relay loop with its lock, lifecycle and
   health reporting in the worker, the wake-up signal, the purge task and
   metrics. Remove `publishChange` from connection producers. Reduce the
   ToolSet sweep cadence to daily.
5. **Later adopters** (each optional, each its own pull request):
   - ToolSet and connection deletion cleanup from #953 as a subscriber to
     `AspectDeleted`.
   - Namespace and connector label propagation as subscribers to namespace
     and connector `AspectLabels`, replacing the direct enqueues in core.

## Host event stream

Host applications can read these changes as an ordered stream through a
separate API. Its design, including how the relay sequences and retains
events for it, is in
[Resource event API](/development/design/resource-event-api/).

## Open questions

- **Retention of task IDs.** Deduplication needs completed tasks retained in
  Redis for at least the row lease (1 minute). The proposal is 10 minutes; confirm
  that's acceptable for Redis memory at expected change rates.
- **Large fan-outs.** Relabeling a large namespace records one row per
  connection whose effective labels changed. That's the real work, but if it
  proves heavy, the relay could dispatch merged namespace-level changes
  instead.
