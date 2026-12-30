---
title: API reference
---

AuthProxy exposes separate application-facing and administrative HTTP APIs.
Both publish generated Swagger 2.0 documentation when the service is running.
For the common envelope and examples of every managed kind, start with
[Resource contracts](/reference/resources/).

| API | Local Swagger UI | Checked-in JSON |
|---|---|---|
| Application API | `http://localhost:8081/swagger/index.html` | [`internal/service/api/swagger/docs.json`](https://github.com/rmorlok/authproxy/blob/main/internal/service/api/swagger/docs.json) |
| Admin API | `https://localhost:8082/swagger/index.html` | [`internal/service/admin_api/swagger/docs.json`](https://github.com/rmorlok/authproxy/blob/main/internal/service/admin_api/swagger/docs.json) |

The Admin URL uses the self-signed development certificate in a local checkout.
Production URLs depend on deployment routing.

:::caution[Breaking contract cutover]

All AuthProxy-owned JSON fields, YAML fields, and URL query/path parameter names
use lowerCamelCase. Snake_case input is rejected; there are no aliases or
migration window. Reset persisted AuthProxy state before deploying this release
instead of starting it against old serialized connector or configuration data.

:::

## Which API to use

- Use the **application API** for host-application resource access and
  connection-scoped proxy requests.
- Use the **Admin API** for operator workflows and broader management
  endpoints.
- Use the **public service** for Marketplace sessions and OAuth browser
  callbacks; its browser-oriented routes are not a substitute for the
  application API.

Every protected request needs an actor JWT or a browser session with the
required namespace, resource, resource-ID, and verb scope. See
[authentication and authorization](/security/authentication-and-authorization/).

## Resource identity and names

Namespace, actor, connector, connection, key, and rate-limit responses expose a
human-readable `metadata.name` alongside their direct identity (`metadata.id`,
or the canonical path for a namespace). Keep using the immutable ID in URLs,
permissions, foreign-key fields, and stored references. Names are for display
and discovery; renaming a resource does not change its URL.

Create requests for actors, connectors, keys, and rate limits may include
`metadata.name`; Connection initiation may include `spec.name`. If omitted,
AuthProxy generates the ID first and uses that ID as the initial name:

```http
POST /api/v1/connections/_initiate
Content-Type: application/json

{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "ConnectionInitiate",
  "metadata": {
    "target": {
      "apiVersion": "authproxy.net/v1alpha1",
      "kind": "Connector",
      "id": "cxr_01example",
      "generation": 3
    }
  },
  "spec": {
    "intoNamespace": "root.acme",
    "name": "production-crm",
    "returnToUrl": "https://app.example.com/integrations/complete"
  }
}
```

Omit the connector generation to select its primary generation. The setup
result is a `ConnectionSetup` action whose `metadata.target` identifies the new
connection and whose `status.type` is `redirect`, `form`, `verifying`,
`complete`, or `error`.

`intoNamespace` is optional. AuthProxy first tries the connector's namespace.
If the actor cannot create connections there but has `connections:create` in
exactly one permitted child namespace, AuthProxy uses that unambiguous child.
It never infers from wildcard permissions or from multiple candidate
namespaces; pass `intoNamespace` explicitly in those cases.

Rename through the immutable ID. The response keeps the same `id` and returns
the new `name`:

```http
PATCH /api/v1/connections/cxn_01example
Content-Type: application/json

{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "Connection",
  "metadata": {
    "name": "production-salesforce"
  },
  "spec": {}
}
```

Names are case-sensitive and unique among live resources of the same type in
the same namespace. A conflicting create or rename returns `409 Conflict` and
does not expose a database constraint. Deleting a resource releases its name
for reuse. The same name may appear on another resource type or in another
namespace.

A connector has one name shared by all definition generations. Rename it with
`PATCH /api/v1/connectors/{connectorId}`. Generation-specific create and update
requests do not accept a separate name. A namespace name is read-only and is
derived from the final segment of its path.

Labels and annotations are also updated only through the parent resource's
`metadata` patch. The former `/labels`, `/annotations`, and namespace `/key`
subroutes do not exist in the resource contract.

### Connector lifecycle and release state

The read-only `status.state` field describes the whole connector. AuthProxy
determines its value from all generations, even when you read an older one.

| Connector state | When it applies |
|---|---|
| `active` | A primary generation exists, even if a newer draft exists too. |
| `draft` | There is no primary and at least one generation is a draft. |
| `archived` | There is neither a primary nor a draft. Older generations can still be `active`. |

Promoting a generation to `primary` makes the connector `active` again.
The lifecycle states `destroying` and `destroyed` take precedence over the
generation rules. Soft-deleted connectors disappear from GET and list responses.

The Marketplace offers `active` connectors for new connections. A connection
request that omits the generation uses the primary. A request that pins a
generation resolves that exact generation even when there is no primary.

Each generation has its own `status.release.state` (`draft`, `primary`, `active`,
or `archived`). The list endpoint determines which field the `state` filter
and `orderBy=state` use.

| Example request | Field used for filtering and ordering |
|---|---|
| `GET /api/v1/connectors?state=active` | Connector lifecycle (`status.state`) |
| `GET /api/v1/connectors/{id}/generations?state=primary` | Generation release (`status.release.state`) |

### Query by name

Collection APIs accept an exact `name` filter in addition to namespace and
label filters:

```http
GET /api/v1/connections?name=production-salesforce&namespace=root.acme
```

The namespace restriction is important when a query can span multiple
namespaces, because those namespaces may contain the same name. Results still
include both `metadata.name` and immutable `metadata.id`.

## List order and pagination

Collection APIs return pages in a stable order. Without `orderBy`, resources
are listed by their immutable ID, and generations are listed oldest first:

| Collection | Default order |
|---|---|
| Actors, connections, connectors, keys, rate limits, Tools, ToolSets | `id` ascending |
| Namespaces | `path` ascending |
| Connector generations (`/connectors/{id}/generations`) | `generation` ascending |
| ToolSet generations (`/toolsets/{id}/generations`) | `generation` ascending |

To sort differently, pass `orderBy` as a field name, optionally followed by a
space and `asc` or `desc`. The direction defaults to `asc`:

```http
GET /api/v1/connections?orderBy=created_at%20desc&limit=50
```

Each endpoint's Swagger description lists the fields it accepts. Rows with
equal values are ordered by ID (or by generation number for generation lists),
so the order is stable from page to page.

To fetch the next page, pass `metadata.continue` as the URL-encoded `continue`
query parameter on the same collection path:

```http
GET /api/v1/connections?continue=<url-encoded-token>
```

The continuation token carries the original filters, order, and page size. The
server ignores new filters and `orderBy` values sent with `continue`. You can
pass `limit` with `continue` to override the page size for that request; when
omitted on a subsequent page, the page size defaults back to the original
`limit`. IDs are random, so request `orderBy=created_at` on the first page when
you need creation order.

You can refresh the JWT between pages if it identifies the same actor and
keeps the same permissions. Changes to the actor's grants, namespace, labels,
annotations, external ID, or JWT restrictions invalidate the token. If you
still have list access, a stale token returns `410 Gone` so callers can
distinguish "restart the list" from malformed or mismatched `400 Bad Request`
tokens. Restart the list with your original filters.

The [resource event stream](#resource-events) is not a paginated collection. It
also uses `continue`, but its tokens stay valid when permissions change.

## Resource events

`GET /api/v1/resource-events` returns published changes to every kind of
resource, oldest first, so a host application can react to them or forward them
to its own queue. It needs the `resource-events:list` permission. [React to
resource changes](/integration/resource-events/) has a complete consumer.

```json
{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "ResourceEventList",
  "metadata": {
    "continue": "eyJ2IjoxLCJhZnRlciI6MTI0NTcsImZpbHRlcnMiOnt9fQ",
    "head": "12502",
    "caughtUp": false,
    "permitted": true
  },
  "items": [
    {
      "apiVersion": "authproxy.net/v1alpha1",
      "kind": "ResourceEvent",
      "metadata": {
        "sequence": "12457",
        "occurredAt": "2026-12-19T15:04:05.123456Z",
        "publishedAt": "2026-12-19T15:04:05.180112Z"
      },
      "resource": {
        "apiVersion": "authproxy.net/v1alpha1",
        "kind": "Connection",
        "id": "cxn_AiAySgWtkxYy6Uuq",
        "namespace": "root.acme"
      },
      "changes": ["created", "labels"],
      "actor": {
        "apiVersion": "authproxy.net/v1alpha1",
        "kind": "Actor",
        "id": "act_9Vt2mQ0cDq3kLx7e"
      }
    }
  ]
}
```

An event says what changed, not the new values. Read the resource for those; it
may have changed again or been deleted since. `changes` contains one or more of
`created`, `state`, `labels`, `spec`, `deleted`, `annotations` and `membership`.
Ignore names you don't recognize. `actor` is absent for background changes. For
a namespace, `resource.id` is its path.

To read the stream reliably:

1. Start with no position for everything still retained, or with `from=latest`
   for new events only. `after=<sequence>` and `from=<RFC 3339 time>` also work.
2. Process the events, then save `metadata.continue`.
3. Pass it back as `continue`. It carries your filters, so send only `limit`
   and `wait` with it.
4. Repeat. With `wait=30s` on every request, you can loop without pausing.

`wait` applies once nothing is left to return. The request then stays open until
a matching event is published, usually returning it straight away and at most
about a second later. If none arrives in time, you get an empty page with a
`continue` token to use as usual. It takes a duration up to `30s`, so give your
HTTP client a longer timeout than that. The server can also return an empty page
early, such as when it restarts. Without `wait`, pause between requests once
`metadata.caughtUp` is `true`.

`from=<time>` starts at the lowest retained sequence published at or after that
time, or at the current head if no event qualifies. The time sets the starting
position once. Events then follow sequence order, so later events can have
earlier publication times. A future time does not delay delivery until then.

If you stop between processing and saving, you receive those events again, so
use `metadata.sequence` to remove duplicates.

Each request scans a limited part of the stream. With a selective filter or a
narrow grant, a page can be short or empty while `caughtUp` is still `false`.

Narrow the stream with `kind`, `changes`, `namespace`, `resourceId` and
`actorId`. All except `namespace` can be repeated to match any of several
values:

```http
GET /api/v1/resource-events?kind=Connection&changes=created&changes=deleted
```

To show a resource's history instead, read newest first with `before=latest`
and pass `continue` back for older pages. `caughtUp` then means you reached the
oldest retained event. `before=<sequence>` starts below that sequence. Neither
works with `wait`:

```http
GET /api/v1/resource-events?before=latest&kind=Connection&resourceId=cxn_AiAySgWtkxYy6Uuq
```

`metadata.permitted` is `false` when your permissions cover none of the
resources that `namespace` and `resourceId` select, so an empty page doesn't
mean that nothing changed.

Events are retained for 7 days by default. `410 Gone` means events after your
position were removed before you read them. To recover, request `from=latest`
and keep its `continue` token, then list the resources you track again, then
resume from that token. Taking the position first means changes made while you
list aren't missed.

## Connection resource shape

Connection reads and lists use the `authproxy.net/v1alpha1` resource envelope.
The connector binding is generation-specific because stored configuration and
credentials are interpreted by that exact connector definition. Connections
are namespace-scoped and are not bound to an individual actor.

```json
{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "Connection",
  "metadata": {
    "id": "cxn_01example",
    "name": "production-salesforce",
    "namespace": "root.acme"
  },
  "spec": {
    "connectorRef": {
      "apiVersion": "authproxy.net/v1alpha1",
      "kind": "Connector",
      "id": "cxr_01example",
      "generation": 3
    },
    "configuration": {"tenant": "acme"}
  },
  "status": {
    "lifecycle": {"state": "configured"},
    "health": {"state": "healthy"},
    "configuration": {
      "configured": true,
      "schema": {
        "$schema": "https://json-schema.org/draft/2020-12/schema",
        "type": "object",
        "required": ["tenant"],
        "properties": {
          "tenant": {"type": "string", "minLength": 1}
        },
        "additionalProperties": true
      }
    }
  }
}
```

Submit setup values through the typed setup actions. AuthProxy validates them
against the connector's form definition and encrypts stored values. Connection
reads return decrypted connector-authored values under `spec.configuration`
and report whether that configuration satisfies its aggregate schema under
`status.configuration.configured`. The server-derived aggregate JSON Schema is
under `status.configuration.schema`; clients cannot set it on a Connection.
The aggregate retains `required` rules from unconditional setup steps. It omits
requirements from conditionally eligible steps because their JavaScript
predicates cannot be represented faithfully by the aggregate JSON Schema;
setup submissions still use each step's original schema for validation.

The aggregate permits additional properties because connector migration hooks
can create configuration fields without a form schema. Those fields are
returned in `spec.configuration`, but remain untyped in the aggregate schema.

Auth-method credentials do not appear in either field. API keys, OAuth client
credentials, access tokens, and refresh tokens remain in dedicated encrypted
credential storage and are never returned through the Connection resource.
Connector authors should use those auth methods for secret material rather
than collecting it in custom setup fields. A caller authorized to get or list
a Connection can read its connector-authored configuration.

The Admin cross-resource endpoint searches names directly and also searches
user-label values:

```http
GET /api/v1/search/resources?q=production&kind=Connection
```

Exact name matches rank before name prefixes, which rank before name
substrings and matching label values. Namespace and resource-ID permissions are
applied before results are returned. Search results are heterogeneous
projections, not partial resource objects. Each item carries one typed
`resourceRef`; partial-result observations live in the list metadata:

```json
{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "SearchResultList",
  "metadata": {
    "truncatedKinds": ["Connection"],
    "incompleteKinds": []
  },
  "items": [
    {
      "resourceRef": {
        "apiVersion": "authproxy.net/v1alpha1",
        "kind": "Connection",
        "id": "cxn_01example",
        "name": "production-salesforce",
        "namespace": "root.acme"
      },
      "labels": {"team": "payments"},
      "matchedLabels": [],
      "updatedAt": "2026-08-16T12:00:00Z"
    }
  ]
}
```

Namespace results use the immutable namespace path as an ID-only reference;
clients can derive the display segment from that path. Search never returns
request events, task history, or other operational projections as if they were
durable resources. See [connector migration notifications](/operations/connector-generation-migrations/#notifications)
for the separate actor-specific notification projection and its view actions.

## Agent connection discovery

Use `GET /api/v1/agent/connections?limit=5` on the application or Admin API to
list connections visible through a permitted current Tool or an effective
`connections:proxy` grant. A permitted Tool can confer visibility even when
its connection is unavailable. The `canProxy` flag reports permission to
send raw proxy requests through the connection.

```json
{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "AgentConnectionList",
  "metadata": {},
  "items": [
    {
      "apiVersion": "authproxy.net/v1alpha1",
      "kind": "AgentConnection",
      "id": "cxn_01example0000001",
      "name": "google-calendar",
      "canProxy": false
    }
  ]
}
```

Results are unique by connection ID and ordered by ID ascending. Set `limit`
between 1 and 100 to control page size (default 5). If `metadata.continue`
is present, pass the URL-encoded token in `continue`; you can optionally pass
`limit` to override the page size for that request, or omit it to default back
to the original limit. Changes to caller permissions or the visible catalog
return `410 Gone` and require restarting the list. Requests without matching
grants return an empty `items` array. Responses use
`Cache-Control: private, no-store`.

## Agent Tool discovery

Use `GET /api/v1/agent/tools` on the application or Admin API to list or search
Tools permitted by the authenticated request. Search defaults to ready Tools
and returns an `authproxy.net/v1alpha1` `ToolDescriptorList`. Results default to
relevance order with search words or Tool ID order without them. An authenticated request
with no matching grants returns an empty `items` array. Responses use
`Cache-Control: private, no-store`.

| Query parameter | Meaning |
| --- | --- |
| `query` | Optional case-insensitive words matched against Tool names, descriptions, keywords, and labels. Up to 512 bytes and 16 distinct words. |
| `labelSelector` | Optional [label selector](/concepts/labels-and-annotations/#label-selectors) on Tool labels. Use `apxy/cxn/-/id=<connection-id>` to select a connection's Tools. |
| `toolSetId` | Optional installed ToolSet ID. |
| `schema` | Descriptor schema detail. One of `none` (default), `compact`, or `full`. Full descriptors also include bounded usage guidance and examples when provided. |
| `includeUnavailable` | Include permitted unavailable Tools when `true`. Defaults to `false`. |
| `orderBy` | `id`, `created_at`, `updated_at`, or `relevance`, optionally followed by `asc` or `desc` (for example, `created_at desc`). Defaults to `id asc` without search words and `relevance desc` with search words. Relevance requires a nonblank query. |
| `limit` | Page size from 1 to 100. Defaults to 5. |
| `continue` | Opaque continuation token from a previous search page. |

For example, `GET /api/v1/agent/tools?query=calendar&limit=5` lists up to five
permitted calendar Tools. When `metadata.continue` is present, repeat the same
search options with the URL-encoded token to get the next page; `limit` may be
overridden for that request or omitted to default back to the original limit. A
changed authorization scope or matching catalog returns `410 Gone`, while
malformed or query-mismatched tokens return `400 Bad Request`. Restart the
search to obtain a fresh page.

`GET /api/v1/agent/tools?orderBy=created_at%20desc` lists the most recently
created permitted Tools first. An explicit ID or timestamp order defaults to
ascending. Relevance defaults to descending. Timestamp ties use Tool ID in
the same direction, and relevance ties use ascending Tool ID.

## Agent Tool descriptor

Use `GET /api/v1/agent/tools/{id}` on the application or Admin API to describe
one Tool by its ID. The response is an `authproxy.net/v1alpha1` `ToolDescriptor`
with `toolId`, `revision`, `name`, `description`, and the bound connection's ID
and name in `connection`. For a generated Tool, `toolSet` gives the source
ToolSet's ID, name, and installed generation. The optional `hints` field
describes behaviors such as read-only use or idempotence.

The default `schema=full` includes `inputSchema` and, where defined,
`outputSchema`. Use `schema=compact` to remove schema descriptions and examples
where safe while retaining validation constraints. Schemas with references that
may depend on annotation values retain their original content. Use `schema=none`
to omit both schemas. The `schema` response field reports the detail returned.
An unsupported value returns `400 Bad Request`.

Full descriptors from search and describe can also return `usage` and
`examples`. Define them in the Tool's annotations, or in an explicit ToolSet's
Tool template annotations.

```yaml
metadata:
  annotations:
    agent.authproxy.net/usage: Use the team's calendar slug and set a small limit.
    agent.authproxy.net/examples: '[{"calendar":"engineering","limit":5}]'
```

Usage accepts up to 2 KiB of UTF-8 text. Examples accept up to 8 KiB of UTF-8
JSON and must be an array of argument objects. An invalid or oversized value is
omitted independently. Request `schema=full` to load these fields.

An authorized Tool with known unavailability still returns `200 OK`, with
`readiness.state` set to `unavailable` and a reason. For example, its connection
may need setup. `connectionHealth`, when present, describes probe or credential
health separately. The descriptor is read-only, and responses use
`Cache-Control: private, no-store`.

A missing Tool and a Tool the authenticated caller cannot describe both return
`404 Not Found`. See the [Tool permission rules](/security/permission-resources-and-verbs/#tool-permissions).

## Tool invocation

Use `POST /api/v1/tools/{id}/_invoke` on the application or Admin API to run an
authorized Tool. Supply a `ToolInvoke` action with the same Tool ID in the URL
and `metadata.target.id`. Pass the arguments as an object, including `{}` for
a Tool without inputs.

```json
{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "ToolInvoke",
  "metadata": {
    "target": {
      "apiVersion": "authproxy.net/v1alpha1",
      "kind": "Tool",
      "id": "tol_01example0000001"
    }
  },
  "spec": {
    "expectedRevision": 7,
    "arguments": { "calendar": "engineering", "limit": 5 }
  }
}
```

The optional positive `expectedRevision` compares the descriptor's revision to the
current revision at admission. Omit it to use the current revision. Invocation
always uses the exact revision that passed authorization. The
[Tool permission rules](/security/permission-resources-and-verbs/#tool-permissions)
apply to the Tool's bound connection.

A formed result returns `200 OK`, including when the Tool reports an error.
The response has an empty `spec` and carries the complete result in
`status.result`.

```json
{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "ToolInvoke",
  "metadata": {
    "target": {
      "apiVersion": "authproxy.net/v1alpha1",
      "kind": "Tool",
      "id": "tol_01example0000001"
    }
  },
  "spec": {},
  "status": {
    "result": {
      "toolId": "tol_01example0000001",
      "revision": 7,
      "invocationId": "tiv_01example0000001",
      "isError": false,
      "structuredContent": { "events": [] },
      "content": [{ "type": "text", "text": "No upcoming events found." }],
      "metadata": { "connectionId": "cxn_01example0000001" }
    }
  }
}
```

`structuredContent` can be any JSON value. `content` preserves ordered text,
images, audio, resource links, and embedded resources. When `isError` is true,
`error` supplies a public code, message, retry advice, and `executionState`
of `notStarted`, `mayHaveExecuted`, or `completed`. Treat `mayHaveExecuted`
as uncertainty about upstream side effects before deciding whether to retry.

HTTP-level failures before a result can be formed use the standard error
envelope.

| Status | Meaning |
| --- | --- |
| `400 Bad Request` | Invalid action, including a mismatch between the URL ID and target ID. Invalid action bodies receive the fixed message `invalid Tool invocation action`. |
| `401 Unauthorized` | Authentication is missing or invalid. |
| `404 Not Found` | The Tool is missing or its invocation grants deny the authenticated caller. |
| `409 Conflict` | The caller is authorized but `expectedRevision` differs. The error is `TOOL_REVISION_CHANGED`. |
| `413 Content Too Large` | The action exceeds the server's argument byte limit plus 64 KiB of envelope overhead. |
| `500 Internal Server Error` | AuthProxy could not form a result. |

Invocation uses [`tools.invocation` limits](/reference/configuration/#tool-invocation-limits),
and responses use `Cache-Control: private, no-store`.

## OpenAPI ToolSet refresh diagnostics

Send `POST /api/v1/toolsets/{id}/_refreshSource` with no body to refresh the
OpenAPI source. The action returns the draft on success. When the source
import fails, the action returns an error, keeps the last successful snapshot,
and records a diagnostic on the draft. If there is no draft, AuthProxy clones
the newest generation's definition to hold the report.

Read `status.importDiagnostics` with
`GET /api/v1/toolsets/{id}/generations/{generation}`. You can also find the
draft and its report with `GET /api/v1/toolsets/{id}/generations`. The logical
ToolSet GET returns the primary when one exists, so use the generation routes
to inspect the draft in that case.

```json
{
  "importDiagnostics": [
    {
      "severity": "error",
      "code": "source-fetch-failed",
      "message": "OpenAPI document fetch returned HTTP 404"
    }
  ]
}
```

A successful refresh or definition edit clears the report. Authorization and
fetch-connection setup errors occur before import and leave the report unchanged.

## ToolSet binding installation status

`GET /api/v1/connections/{id}/toolsets` returns the bindings visible to the caller.
Inspect `status.conditions` on a binding for the `Installed` condition.

| `status` | `reason` | Meaning |
| --- | --- | --- |
| `False` | `InventoryPending` | The connection is configured and the binding is waiting for its first inventory. |
| `False` | `ConnectionNotReady` | First installation requires a configured connection. Read the connection's state to check whether it needs setup, re-enabling, or reconnection. |
| `False` | `TemplateValidationFailed` | A template in the current ToolSet primary failed validation for this connection. `observedGeneration` identifies the failed release. |
| `True` | `InventoryInstalled` | The binding has an inventory at `status.appliedGeneration`. |

A failure applies to the current selector revision and connector generation of
a configured connection. While the connection is configured, a change to those
inputs or to the primary returns the binding to `InventoryPending` until a new
failure is recorded or installation succeeds. Validation failures use a fixed
message. For installed bindings, `Installed` describes the inventory that is
already present independently of the connection's current state.

## Actor resource shape

Actor create, read, update, and list operations use the
`authproxy.net/v1alpha1` resource envelope. Namespace and identity fields live
in `metadata`; the host identity and permissions live in `spec`:

```http
POST /api/v1/actors
Content-Type: application/json

{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "Actor",
  "metadata": {
    "namespace": "root.acme",
    "name": "billing-service",
    "labels": {"team": "payments"}
  },
  "spec": {
    "externalId": "svc_billing",
    "permissions": [
      {
        "namespace": "root.acme.**",
        "resources": ["connections"],
        "verbs": ["list", "get", "proxy"]
      }
    ]
  }
}
```

Updates use the same type metadata and require both `metadata` and `spec`,
even when one section has no changes:

```json
{
  "apiVersion": "authproxy.net/v1alpha1",
  "kind": "Actor",
  "metadata": {"labels": {"team": "platform"}},
  "spec": {}
}
```

`spec.signingKey` is write-only. AuthProxy encrypts supplied signing material
and reports only `status.signingKeyConfigured` in returned resources. An
explicit `"signingKey": null` in an update removes the actor-specific key.

## Regenerate specifications

Swagger artifacts are generated from Go route annotations. Run:

```bash
./scripts/generate-swagger.sh
```

The repository preflight runs the same generation and fails if the checked-in
artifacts are stale:

```bash
./scripts/preflight.sh
```

For task-oriented request examples, start with
[proxying requests](/sdks/proxying/) and the
[JavaScript SDK](/sdks/javascript/).
