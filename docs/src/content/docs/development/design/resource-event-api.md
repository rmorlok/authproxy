---
title: Resource event API
description: Design for an API that lets a host application read AuthProxy's resource changes as an ordered, resumable event stream, under its own permission.
pagefind: false
banner:
  content: Proposed implementation contract — this page specifies a target design, not currently shipped behavior.
---

A host application that embeds AuthProxy keeps its own records about the
resources AuthProxy manages. When a user creates a connection, the host may
want to create its own model around it, start an onboarding email campaign for
that third party, or update a billing record. Today the host can only find
out by polling each resource's list endpoint and comparing it with what it saw
last time.

AuthProxy already records every resource change in the `resource_changes`
outbox, in the same transaction as the write
([Resource change events](/development/design/resource-change-events/)). This
design publishes those changes to host applications as an ordered event
stream. A host reads the stream with a cursor, at its own pace, and can
forward each event to its own queue, such as Kafka.

## Goals

- **Reliable walk.** A consumer that saves its position and resumes from it
  never skips an event, and can tell when it has fallen too far behind to
  resume.
- **Separate permission.** Reading events needs its own permission. Reading
  the changed resource still needs that resource's own permission.
- **Same scoping as resources.** A grant can be limited to a namespace
  matcher and to resource IDs, and the stream is filtered to match.
- **Filtering in the data store.** Permission scoping and the caller's own
  filters run as one indexed query over the event table, with no joins to the
  resource tables.
- **Bounded cost.** No request scans an unbounded number of rows, however
  selective its filters are.

### Non-goals

- **Values in events.** Events say what changed, not the new values, as in
  the outbox. The host reads the resource for its current state.
- **Push delivery.** Webhooks and server-side consumer groups are possible
  later on top of the same table (see [Later work](#later-work)).
- **Replacing the outbox.** Internal subscribers keep using the relay and
  asynq. The event table is a second output of the relay.
- **Long-term history.** The stream keeps days of events, enough to resume
  after an outage. Audit and history queries over months belong in the
  optional archive (see [Archive](#archive)).

## Why not read the outbox directly

The outbox can't serve as the stream as it stands:

- **No safe position.** An outbox row's `id` is assigned when the row is
  inserted, not when its transaction commits. On PostgreSQL a lower `id` can
  commit after a higher one, so a consumer that resumes "after id N" can skip a
  row that committed late. The relay avoids this by claiming unpublished rows
  rather than reading past a position, which only works for a single reader
  that marks rows.
- **Short retention.** Published rows are purged after 24 hours. Host
  consumers need days, so they can survive an outage or a deploy freeze.
- **Hot table.** The relay claims from the outbox every second. Longer
  retention and the extra indexes that filtering needs would slow it down.
- **Lease columns.** `claimed_until`, `claim_token` and `published_at` are
  relay internals and mean nothing to a consumer.

## Design overview

```mermaid
flowchart LR
  W["Write transaction"] --> O[("resource_changes<br/>outbox")]
  O --> R["Relay"]
  R -->|"asynq tasks"| S["Internal subscribers"]
  R -->|"same transaction<br/>as mark published"| E[("resource_events<br/>sequenced, retained")]
  E --> A["GET /api/v1/resource-events"]
  A --> H["Host consumer"]
  H --> K["Host queue (Kafka)"]
```

The relay already marks each claimed batch published in one transaction. In
that transaction it also copies the batch's rows into a new `resource_events`
table and gives each one the next number in a single, gap-free sequence. The
API reads that table by sequence.

## Sequencing

The event table's `sequence` is the consumer's position, so it must never
appear out of order: once a consumer has seen sequence N, no event with a
lower sequence may become visible later.

- **A counter row.** A one-row table, `resource_event_sequence`, holds the
  next sequence. The relay's publish transaction first marks the outbox rows
  published, returning the rows that still carried its claim token. It then
  runs `update resource_event_sequence set next = next + :count returning next`
  for that many rows, numbers those rows' events from the returned range in
  outbox `id` order, and inserts them.
- **Why this is ordered.** The `UPDATE` locks the counter row until the
  transaction commits or rolls back. A second publish transaction waits for
  that lock, so it gets higher numbers and can only commit after the first
  one has finished. Visible sequences therefore only grow. A rolled-back
  transaction gives its range back with the rollback, so sequences have no
  gaps.
- **Why not a database sequence.** A PostgreSQL `sequence` or `bigserial`
  hands out numbers without waiting for earlier transactions to commit, which
  is the same problem the outbox `id` has.
- **No write contention.** Only the relay lock holder publishes, so the
  counter lock is uncontended in normal operation. It only serializes the old
  and new holder during a lock handover, which is what keeps the order then.
- **SQLite** allows one writer at a time, so it is ordered anyway. It uses
  the same counter for one code path.
- **Exactly once in the table.** The copy happens in the transaction that
  marks the batch published, and marking requires the batch's claim token. A
  batch that is reclaimed after a failed dispatch is copied only when it is
  finally marked, so every outbox row produces exactly one event.

### One event per outbox row

The relay merges rows for the same resource before dispatching to internal
subscribers. The event table does not: it gets one event per outbox row.

- Each event keeps the actor who made that change. A merged event would have
  to pick one.
- How rows merge depends on how the relay happens to batch them, which a
  consumer shouldn't have to reason about.
- The cost is volume. A namespace relabel records one row per affected
  connection either way, so merging saves little for the common bulk case.

## Storage

The event table lives in the main database, PostgreSQL or SQLite, next to the
outbox. Request events are stored in the `app_metrics` database, which is
often ClickHouse, but that store doesn't fit a reliable stream:

- **Exactly once needs the same transaction.** Events are written in the
  transaction that marks the outbox rows published. ClickHouse can't join that
  transaction. Writing to it before marking risks duplicates if marking fails,
  and writing after risks losing events in a crash between the two.
- **Positions need commit-ordered visibility.** A consumer resumes after
  sequence N, so a lower sequence must never appear after a higher one. That
  comes from the counter-row lock held until commit. ClickHouse inserts can
  become visible late and out of order, especially with async inserts or
  replicas, which would let a cursor skip events.
- **Request events are analytics.** They go through the buffered
  `app_metrics` store, which batches writes and can lose a buffer in a crash.
  That's acceptable for metrics, not for a stream hosts build records from.
- **ClickHouse is optional.** The `app_metrics` database can be ClickHouse,
  PostgreSQL or SQLite, so a stream stored there would have different
  guarantees depending on how analytics is configured.
- **The volume fits.** About 1–2 GB on PostgreSQL for 1 million changes a day
  at 7 days of retention (see [Operations](#operations)), and every read is
  bounded to one window of the primary key.

Moving the stream itself to ClickHouse only makes sense at volumes PostgreSQL
can't handle. Sequences would still be assigned in the main database. A
shipper would copy events with synchronous, deduplicated inserts and record
the highest sequence it had copied, and the API would read only up to that
mark. That adds a shipper, a watermark and deduplication, so it is left until
it's needed.

## Table

```sql
-- PostgreSQL; SQLite uses integer and timestamp.
create table resource_events (
  sequence      bigint primary key,
  resource_kind text        not null,
  resource_id   text        not null default '',
  namespace     text        not null,
  aspects       integer     not null,
  actor_id      text,
  occurred_at   timestamptz not null, -- the outbox row's created_at
  published_at  timestamptz not null  -- when the relay copied it
);

create index idx_resource_events_kind_sequence
  on resource_events (resource_kind, sequence);
create index idx_resource_events_resource_sequence
  on resource_events (resource_id, sequence);
create index idx_resource_events_published_at
  on resource_events (published_at);

create table resource_event_sequence (
  id   integer primary key check (id = 1),
  next bigint  not null
);
insert into resource_event_sequence (id, next) values (1, 1);
```

- **No joins.** Every field the API filters on is a column of this table,
  including `namespace`, which is copied from the outbox row. The namespace of
  a resource that moved is the namespace it had when the change was recorded.
- **Namespace filtering** uses the existing namespace matcher SQL, an
  equality or prefix comparison on `namespace`, within a sequence range (see
  [Bounded scans](#bounded-scans)). It needs no index of its own, because the
  scan is already bounded by sequence.
- **Retention** is set by a new `resource_events.retention` setting, 7 days by
  default. A daily task deletes events whose `published_at` is older. Because
  `published_at` grows with `sequence`, this always removes a prefix of the
  stream, so the oldest retained sequence is simply `min(sequence)`.
- **Deleted resources.** Events outlive the resources they name, until
  retention removes them.

## API

```http
GET /api/v1/resource-events
```

The endpoint is on the API service (port 8081) and the admin API, like other
resource lists. It returns events in ascending sequence order.

### Response

```yaml
apiVersion: authproxy.net/v1alpha1
kind: ResourceEventList
metadata:
  continue: "eyJhZnRlciI6MTI0NTgsImZpbHRlcnMiOnsuLi59fQ"
  head: "12502"
items:
  - apiVersion: authproxy.net/v1alpha1
    kind: ResourceEvent
    metadata:
      sequence: "12457"
      occurredAt: "2026-12-19T15:04:05.123456Z"
      publishedAt: "2026-12-19T15:04:05.180112Z"
    resource:
      apiVersion: authproxy.net/v1alpha1
      kind: Connection
      id: cxn_AiAySgWtkxYy6Uuq
      namespace: root.acme
    changes: [created, labels]
    actor:
      kind: Actor
      id: act_9Vt2mQ0cDq3kLx7e
```

- **`sequence`** is a decimal string, so JavaScript consumers don't lose
  precision. Consumers use it as the idempotency key when forwarding events.
- **`resource`** is an `ObjectReference`. Reading the resource it names needs
  that resource's own `get` permission. For a namespace, `id` is empty and the
  namespace path is in `namespace`.
- **`changes`** lists the aspects by name: `created`, `state`, `labels`,
  `spec`, `deleted`, `annotations` and `membership`. An event has at least one.
  New aspects can be added, so consumers must ignore names they don't know.
- **`actor`** is the actor whose request made the change, or absent for
  background changes such as label propagation.
- **`metadata.continue`** is returned on every response, including one with no
  items. It encodes the position to resume from and the request's filters. A
  consumer saves it and passes it back. It is not an end-of-list marker,
  because the stream never ends.
- **`metadata.head`** is the newest sequence that existed when the request
  ran. A consumer whose position is at or past it has caught up.

### Parameters

| Parameter | Meaning |
|---|---|
| `continue` | Resume from a previous response. All other parameters except `limit` and `wait` are taken from it and must not be repeated. |
| `after` | Start after this sequence. `0` means the oldest retained event. |
| `from` | Start at `latest` (only events published after this request) or at a timestamp (`publishedAt >= from`). |
| `kind` | Resource kinds to include, repeatable: `connection`, `connector`, `toolset` and so on. |
| `changes` | Include only events with at least one of these aspects, repeatable. |
| `namespace` | A namespace matcher, intersected with the caller's allowed namespaces, as on other lists. |
| `resourceId` | Resource IDs to include, repeatable, at most 100. |
| `actorId` | Include only changes made by these actors, repeatable. |
| `limit` | Maximum events per response, 1–500, default 100. |
| `wait` | Hold the request up to this long (at most 30 seconds) when no matching events are available yet. |

`after` and `from` are mutually exclusive, and a request without either
starts at the oldest retained event.

Every filter becomes a `WHERE` clause on `resource_events`. `kind` and
`changes` are the main tools for a host that only cares about, say,
connection creation and state:

```http
GET /api/v1/resource-events?kind=connection&changes=created&changes=state&changes=deleted
```

`changes` is an any-of match, `aspects & :mask <> 0`. An event that also
carries other aspects is still returned with all of them.

### Bounded scans

A selective filter could otherwise make one request scan most of the table
to find a handful of rows. Each request instead scans one window of the
sequence:

```sql
select ... from resource_events
 where sequence > :after
   and sequence <= :after + :window
   and <permission and filter predicates>
 order by sequence
 limit :limit
```

- The window is 10,000 sequences by default. Sequences have no gaps, so a
  window is at most that many rows, using the primary key.
- If the page fills before the window ends, `continue` points just after the
  last event returned. Otherwise it points at the end of the window, or at
  `head` if that comes first, so the next request starts past rows this one
  already ruled out.
- A response can therefore have fewer than `limit` events, or none, while
  more exist. Consumers keep reading until their position reaches `head`.
- The `kind` and `resource_id` indexes let the planner use a narrower path
  when those filters are selective. The window keeps the worst case bounded
  either way.

### Waiting for events

With `wait`, a request at the head of the stream doesn't return an empty
page immediately. It waits for the next publish and then reads again, or
returns empty with the same `continue` when `wait` expires.

- After its publish transaction commits, the relay sends a Redis pub/sub
  message on `resource_events:published`, carrying the new head. API
  processes subscribe once and wake their waiting requests.
- A lost message costs at most one poll interval: waiting requests also
  re-read every second.
- Waiting requests hold no database connection while they wait.

### Errors

- **`410 Gone`** when the position is older than the oldest retained event.
  The body includes the oldest retained sequence. The consumer has missed
  events and must resynchronize, for example by listing the resources it
  tracks, then resume from `from=latest` or from the oldest sequence.
- **`400`** for an invalid parameter, or a `continue` that doesn't decode or
  was combined with other filters.
- **`403`** when the caller has no `resource-events:list` grant at all. A
  grant that matches no events returns empty pages, as other lists do.

## Permissions

Reading events uses a new permission resource:

| Resource type | Verbs | Controls |
|---|---|---|
| `resource-events` | `list` | Reading the resource event stream. It reveals which resources changed, when, which aspects and by which actor, but no resource values. It grants no access to the resources themselves. |

The route checks `ForResource("resource-events").ForVerb("list")`. Each grant
is evaluated against the event's own fields:

- **Namespace.** The grant's namespace matcher is matched against the event's
  `namespace`, as for any resource.
- **Resource IDs.** A grant with `resourceIds` matches only events whose
  `resource_id` is in that list. Namespace events have no ID, so a grant
  limited to IDs never includes them.
- **Request restrictions.** A request-level JWT restriction narrows the
  actor's grants as it does elsewhere. An event must match both.

### Pushing permissions into the query

Other list endpoints apply namespace matchers in SQL and check resource IDs
in memory after fetching a page. That doesn't work well for a stream, where
an in-memory filter could discard every row of every page. This endpoint puts
both into SQL:

- Each grant becomes a clause: the namespace matcher, plus
  `resource_id in (...)` when the grant lists IDs. The actor's grants are the
  `OR` of their clauses.
- Request restrictions produce a second `OR` of clauses, and the query
  requires both: `(actor clauses) AND (restriction clauses)`.
- The caller's own `namespace`, `resourceId` and other filters are `AND`ed on
  top. They can only narrow the result.

This needs one new helper on the permission validator. It returns the
matching grants as (namespace matcher, resource IDs) pairs for the route's
resource and verb, for both the actor and the request restriction, instead of
only the namespaces `GetEffectiveNamespaceMatchers` returns today. As a second
check, the route validates every returned event in memory with the existing
`ValidateNamespaceResourceId`, which costs no reads. A row that fails that
check indicates a bug in the SQL predicates, so the route logs an error and
drops it.

The permission reference
(`docs/src/content/docs/security/permission-resources-and-verbs.md`) gains
the `resource-events` row when the endpoint ships.

## Consumer guidance

A host that forwards events to its own queue runs one loop:

1. Load the saved `continue` token, or start with `from=latest` (or `after=0`
   to include everything still retained).
2. `GET /api/v1/resource-events` with `wait=30s`.
3. Publish each event to the queue, keyed by `sequence` (or by resource ID if
   per-resource ordering matters downstream).
4. After the queue acknowledges, save the response's `continue`.
5. On `410 Gone`, resynchronize and resume.

- **At-least-once.** A crash between steps 3 and 4 republishes the same
  events after restart. Downstream consumers deduplicate on `sequence`.
- **Order.** Events for one resource arrive in the order their changes were
  published. That's commit order for writes to one row, which lock it.
- **Several consumers.** The server keeps no consumer state, so any number of
  consumers can read with their own positions and filters.
- **Reading resources.** An event's resource may have changed again, or been
  deleted, by the time the host reads it. Hosts should treat the read as the
  current state, not as the state at that event. A `deleted` event's resource
  may already return `404`.

The Go client and CLI gain a `resource-events tail` command that runs this
loop and prints events as JSON lines, as a reference consumer.

## Security

- **What's exposed.** An event reveals that a resource exists, its ID and
  namespace, when it changed, which aspects changed and which actor made the
  change. That's less than `get` on the resource, but more than nothing, so
  `resource-events:list` should be granted to the host's integration actor,
  not to end-user actors.
- **No values.** Labels, annotations, specs and credentials never appear in
  events. A host that needs them reads the resource and needs that permission.
- **Actor IDs** of other actors are visible to anyone who can read the
  stream for that namespace. That's the main new disclosure. A grant limited
  to one namespace only exposes actors who changed resources in it.

## Operations

- **Metrics.** The relay reports events copied, the current head, and the
  copy's share of publish-transaction time. The API reports requests, events
  returned, windows scanned per request and waiting requests.
- **Storage.** About 150 bytes per event plus indexes. At 1 million changes
  a day and 7 days of retention, that's roughly 1–2 GB on PostgreSQL.
- **Relay cost.** The publish transaction gains one counter update and one
  multi-row insert per batch. Batches are already 100 rows.

## Archive

Hosts and operators may also want history the stream doesn't keep, such as
who changed a connection last quarter or how many connections were created
each week. An optional archive copies events to the `app_metrics` database,
where they can be kept for months and queried alongside request events.

- **Copying.** A periodic task reads `resource_events` after the position it
  last archived and writes the events to an `app_metrics` table, keyed by
  `sequence`. It stores its position in `task_checkpoints` only after a write
  succeeds, so a crash repeats a batch rather than skipping one. On
  ClickHouse the table is a `ReplacingMergeTree` ordered by `sequence`, so
  repeated batches collapse.
- **Not a stream.** The archive is for queries, not for resuming: it has no
  `continue` token and makes no ordering promise while copies are in flight.
  Hosts that forward events still read `/api/v1/resource-events`.
- **Retention.** A separate `resource_events.archive.retention` setting,
  defaulting to the `app_metrics` retention, so the main database can keep a
  short stream while the archive keeps more.
- **Off by default.** It is enabled with `resource_events.archive.enabled`, and
  only makes sense where the `app_metrics` database is a separate warehouse.
- **Access.** Archive queries would be a separate endpoint, or part of the
  application metrics API, behind the same `resource-events:list` permission
  and namespace filtering. Its shape is left for when it is built.

## Alternatives considered

- **Add a sequence column to `resource_changes`.** It avoids copying rows,
  but the outbox would need longer retention and more indexes on the table
  the relay claims from every second, and API reads would compete with
  claims.
- **Assign the sequence at write time.** Every write transaction in the
  system would take the counter lock, serializing all writes.
- **Use the outbox `id` with a safety lag.** Reading only rows older than a
  few seconds narrows the commit-order gap but doesn't close it, since a
  transaction can stay open longer than any fixed lag.
- **Store the stream in ClickHouse.** It can't join the publish
  transaction or guarantee commit-ordered visibility, so the stream would
  need a shipper, a watermark and deduplication (see [Storage](#storage)).
  It remains an option for very large deployments, and ClickHouse is used
  for the archive instead.
- **Webhooks first.** Push delivery needs retries, signing, endpoint
  management and back-pressure. A pull API is simpler to make reliable, and
  webhooks can later read from the same table.
- **Filter permissions in memory.** It works for other lists, but a stream
  scoped to one small namespace could return empty pages for a long time
  while still reading every event.

## Implementation plan

1. **Event table and relay copy.** Migrations for both providers, the
   counter, the copy inside `MarkResourceChangesPublished`, the purge task,
   the retention setting, and relay metrics. Tests for ordering across a
   relay handover on PostgreSQL.
2. **Permission clauses.** The validator helper that returns (namespace
   matcher, resource IDs) pairs for actors and request restrictions, and the
   SQL builder for them, with tests that match the in-memory checks.
3. **List endpoint.** `GET /api/v1/resource-events` with filters, windows,
   `continue` tokens, `410 Gone`, the `ResourceEvent` schema, Swagger docs,
   and the permission reference row.
4. **Waiting.** The publish notification and `wait`.
5. **Client and docs.** `resource-events tail` in the CLI, and an
   integration guide that shows forwarding to a queue.
6. **Archive (optional).** The copy task, the `app_metrics` table for each
   provider, retention, and the query endpoint.

## Open questions

- **Kind-level grants.** Should a grant be able to allow only some kinds,
  for example only connection events? The permission model has no field for
  it. One option is verbs per kind, such as `list/connection`, alongside
  `list` for all kinds.
- **Label filtering.** Hosts may want "connections labeled `tier=paid`".
  That needs the resource's labels, which the event table doesn't have.
  Copying a label snapshot onto each event would allow it without joins, at a
  storage cost and with the caveat that it shows labels at the time of the
  change.
- **Internal kinds.** Generated Tools record a change for every install. Is
  that useful to hosts, or should generated Tool events be left out of the
  table to save space?
- **Retention default.** 7 days covers a long weekend outage. Is that the
  right default for self-hosted deployments with small databases?

## Later work

- **Webhooks.** A delivery worker per registered endpoint reads the table
  with its own stored position, so it reuses ordering, filtering and
  retention.
- **Server-side positions.** Named subscriptions that store their position in
  AuthProxy, for hosts that don't want to store `continue` themselves.
