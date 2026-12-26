---
title: Resource event API
description: Design for an API that lets a host application read AuthProxy's resource changes as an ordered, resumable event stream, under its own permission.
pagefind: false
banner:
  content: Implemented design. For how to consume the stream, see the resource event integration guide.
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
resource lists. It returns events in ascending sequence order, or newest first
with [`before`](#reading-newest-first).

### Response

```yaml
apiVersion: authproxy.net/v1alpha1
kind: ResourceEventList
metadata:
  continue: "eyJ2IjoxLCJhZnRlciI6MTI0NTcsImZpbHRlcnMiOnt9fQ"
  head: "12502"
  caughtUp: false
  permitted: true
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
  that resource's own `get` permission. A namespace is referenced by its path in
  `id`, as elsewhere in the API, and has no `namespace`.
- **`changes`** lists the aspects by name: `created`, `state`, `labels`,
  `spec`, `deleted`, `annotations` and `membership`. An event has at least one.
  New aspects can be added, so consumers must ignore names they don't know.
- **`actor`** is the actor whose request made the change, or absent for
  background changes such as label propagation.
- **`metadata.continue`** is returned on every response, including one with no
  items. It encodes the position to resume from and the request's filters. A
  consumer saves it and passes it back. It is not an end-of-list marker,
  because the stream never ends. Unlike other list cursors, it is not encrypted
  or bound to the caller's permissions: it holds only what the caller could
  send as parameters, permissions are applied on every request, and a saved
  position must survive a change of grants or an encryption key rotation.
- **`metadata.head`** is the newest sequence that existed when the request
  ran.
- **`metadata.caughtUp`** is `true` when `continue` is at `head`. A consumer
  can't compare the two itself, because `continue` is opaque.
- **`metadata.permitted`** is `false` when the caller's grants cover none of the
  resources that `namespace` and `resourceId` select. Such a request returns
  empty pages, as other lists do, and this tells it apart from a resource with
  no changes. It is worked out from the grants and filters alone, so it doesn't
  say whether a resource exists.

### Parameters

| Parameter | Meaning |
|---|---|
| `continue` | Resume from a previous response. All other parameters except `limit` and `wait` are taken from it and must not be repeated. |
| `after` | Start after this sequence. `0` means the oldest retained event. |
| `from` | Start at `latest` (only events published after this request) or at a timestamp: the lowest retained sequence published at or after it, or the current head if no event qualifies. |
| `before` | Read newest first, below this sequence, or from the newest event with `latest`. See [Reading newest first](#reading-newest-first). |
| `kind` | Resource kinds to include, repeatable: `Connection`, `Connector`, `ToolSet` and so on, as in `resource.kind`, ignoring case. |
| `changes` | Include only events with at least one of these aspects, repeatable. |
| `namespace` | A namespace matcher, intersected with the caller's allowed namespaces, as on other lists. |
| `resourceId` | Resource IDs to include, or paths for namespaces, repeatable, at most 100. |
| `actorId` | Include only changes made by these actors, repeatable, at most 100. |
| `limit` | Maximum events per response, 1–500, default 100. |
| `wait` | Hold the request up to this long (at most 30 seconds) when no matching events are available yet. |

`after`, `from` and `before` are mutually exclusive, and a request without any
of them starts at the oldest retained event.

A `from` timestamp sets the starting position once; it is not a filter. Events
then follow sequence order, so later events can have earlier publication times,
because two relays overlapping during a handover can number and timestamp their
batches in opposite orders. A future timestamp does not delay delivery until
that time.

A parameter that is present but empty, such as `namespace=`, is an error rather
than the same as leaving it out.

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
  more exist. Consumers keep reading until `caughtUp` is `true`.
- The `kind` and `resource_id` indexes let the planner use a narrower path
  when those filters are selective. The window keeps the worst case bounded
  either way.

### Reading newest first

A page that shows a resource's history wants its latest changes first, and
older ones only on request. `before` reads the stream in that direction:

```http
GET /api/v1/resource-events?before=latest&kind=Connection&resourceId=cxn_AiAySgWtkxYy6Uuq&limit=20
```

- Each request scans one window below its position, so pages can be short or
  empty just as when reading forward. A quiet resource on a busy server can take
  several requests to find, and the reader chooses when to stop.
- `continue` keeps going back with the same filters. Events published meanwhile
  don't shift the pages, because the position is a sequence.
- `caughtUp` means the reader has reached the oldest retained event.
- Retention only shortens the history, so an old position isn't `410 Gone`. It
  returns an empty page with `caughtUp: true`. A position past the head is still
  `410 Gone`.
- `wait` is an error, because new events are only added at the other end.
- Its `continue` token has its own version. A server from before `before`
  existed rejects one, rather than reading it as the start of the stream.

This direction is for display. Use the forward direction to process events.

The Admin UI's **History** section on resource detail pages uses it, with the
signed-in actor's own permissions. The section is hidden when that actor has no
`resource-events:list` grant that covers the resource, which `permitted` tells
it.

### Waiting for events

With `wait`, a request at the head of the stream doesn't return an empty
page immediately. It waits for the next publish and then reads again, or
returns empty when `wait` expires. `continue` is then the same as before,
unless events that didn't match were published meanwhile. In that case it has
moved past them, so the next request doesn't scan them again.

- Only a caught-up request waits. One whose window held no matches returns
  its empty page at once, so a request never scans more than one window of
  old events.
- After its publish transaction commits, the relay sends a Redis pub/sub
  message on `resource_events:published`. Each API service subscribes once,
  when its first request waits, and wakes all its waiting requests. The
  message is empty: a woken request has to read the head from the database
  anyway, so that it only moves past events it can see.
- A lost message costs at most one poll interval: waiting requests also
  re-read every second.
- Waiting requests hold no database connection while they wait.
- A waiting request keeps the grants it started with, so a revoked permission
  can take up to 30 seconds to apply to it.
- When a server shuts down, it answers its waiting requests with an empty
  page. They would otherwise outlast the graceful shutdown, which allows
  5 seconds.

### Errors

- **`410 Gone`** when the position is older than the oldest retained event.
  The body includes the oldest retained sequence. The consumer has missed
  events and must resynchronize, for example by taking a new position with
  `from=latest`, listing the resources it tracks, and then resuming from that
  position. The oldest sequence is checked after the events are read, so
  retention that runs during a request is noticed. A position past the head
  gets the same response, because it belongs to another stream, such as before
  a restore from backup.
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
  `resource_id in (...)` when the grant lists IDs. The query takes the `OR` of
  the clauses, and with no clauses it matches nothing. Grants on the same
  matcher are merged into one clause, and the `OR` is built as a balanced tree,
  because SQLite rejects expressions more than 1,000 levels deep.
- Request restrictions are intersected with the actor's grants before the
  query is built. Overlapping namespace matchers are always nested, so each
  pair of a grant and a restriction gives at most one narrower clause.
- The caller's own `namespace`, `resourceId` and other filters can only narrow
  the result. `namespace` is intersected with the clauses in the same way, and
  the others are `AND`ed on top.
- Namespaces are compared as literal prefixes, not with `LIKE`. Namespace
  names can contain `_`, which `LIKE` treats as a wildcard, and SQLite's `LIKE`
  ignores case. Either could let a grant reach a sibling namespace.

`GetEffectiveResourceGrants` on the permission validator returns these clauses
as (namespace matcher, resource IDs) pairs for the route's resource and verbs,
instead of only the namespaces that `GetEffectiveNamespaceMatchers` returns.

As a second check, the route validates every returned event in memory with the
existing `ValidateNamespaceResourceId`, which costs no reads. A row that fails
that check indicates a bug in the SQL predicates, so the route logs an error
and drops it. The in-memory check is looser in one case: it treats an empty
resource ID as a check that isn't about one resource, so it passes a namespace
event for a grant limited to IDs. The SQL never returns that event.

The [permission reference](/security/permission-resources-and-verbs/) has the
`resource-events` row.

## Consumer guidance

A host that forwards events to its own queue runs one loop:

1. Load the saved `continue` token, or start with `from=latest` (or `after=0`
   to include everything still retained).
2. `GET /api/v1/resource-events` with `wait=30s`. Leave `wait` out when there is
   no saved token, and save the new one right away. A consumer that stopped
   during that first wait would otherwise restart from a newer `latest`.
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

The CLI's [`resource-events tail`](/development/cli/#ap-resource-events-tail)
command runs this loop and prints events as JSON lines, as a reference consumer.
[React to resource changes](/integration/resource-events/) is the integration
guide, with a consumer that forwards to Kafka.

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
6. **Resource history.** `before` and `permitted` on the list endpoint, and the
   Admin UI section that uses them.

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
