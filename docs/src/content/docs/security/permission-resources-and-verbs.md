---
title: Permission Resources and Verbs
description: Reference every resource type and verb available in AuthProxy permissions.
---

Use this reference when granting actor permissions or adding request-level JWT
restrictions. Resource and verb strings are exact and case-sensitive. Although
the permission schema accepts any non-empty string, only the combinations that
AuthProxy checks have an effect.

`*` is valid in either `resources` or `verbs` and matches every value in that
dimension. Prefer the explicit values below for least-privilege grants.

## Resource and Verb Matrix

| Resource type | Available verbs | Controls |
|---|---|---|
| `actors` | `create`, `delete`, `get`, `list`, `update` | Actor records, permissions, labels, annotations, and signing keys |
| `app-metrics` | `query`, `schema` | Aggregate application-metric queries and metric-schema discovery |
| `connections` | `create`, `disconnect`, `force_state`, `get`, `list`, `proxy`, `update`, and Tool-defined verbs | Connection setup, configuration, lifecycle, ToolSet binding migration, authenticated proxy requests and OpenAPI source fetches, agent connection and Tool discovery, and Tool invocation (`POST /tools/{id}/_invoke`) |
| `connectors` | `archive`, `create`, `disconnect_all`, `force_state`, `get`, `list`, `list/generations`, `update` | Connector definitions, generations, metadata, and lifecycle operations |
| `keys` | `create`, `delete`, `get`, `list`, `update` | Reusable signing and encryption-key resources; `delete` also gates `DELETE /keys/{id}/unused`, which rejects namespace references and encryption history |
| `namespaces` | `create`, `get`, `list`, `update` | Namespace records, metadata, and namespace key assignments |
| `rate_limits` | `create`, `delete`, `get`, `list`, `update` | Rate-limit rules, overrides, and related evaluation endpoints |
| `request-events` | `get`, `list` | Individual and listed proxy request events. Lists intersect the requested namespace with the caller's grants before pagination |
| `resource-events` | `list` | Reading the [resource event stream](/reference/api/#resource-events): which resources changed, when, which aspects, and by which actor, but never their values. It grants no access to the resources, and access to the resources doesn't grant it. A grant with `resourceIds` covers only events for those resources, so it never includes a namespace's own events. The Admin UI shows a resource's **History** section only to actors with this permission for it |
| `secrets` | `replay` | Unredacted replay of secret-tagged fields in an otherwise authorized API response |
| `tools` | `create`, `delete`, `get`, `list`, `update` | Management of standalone Tool definitions under `/tools`. Generated Tools are readable here and updated through their ToolSet |
| `toolsets` | `create`, `delete`, `get`, `list`, `list/generations`, `update` | ToolSet definitions and generations under `/toolsets`. `create` also gates direct creation of draft generations. `update` gates logical metadata and selector changes, draft edits, publication, and OpenAPI source refresh (`POST /toolsets/{id}/_refreshSource`). `get` limits which ToolSets `GET /connections/{id}/toolsets` returns. `list/generations` also gates the target of a binding migration |
| `task_monitoring` | `get`, `list`, `manage` | Asynq queue, server, scheduler, and task inspection or mutation. Polling an actor's own action uses the encrypted task ID. |
| `workflow_monitoring` | `get`, `list`, `manage` | Workflow instance inspection, cancellation, and removal |

On both the API and Admin API, `GET /api/v1/tasks/{taskId}` requires
authentication. For [connector lifecycle actions](/operations/connector-lifecycle/#task-polling),
the authenticated actor must match the actor in the encrypted task ID.
Polling requires no monitoring grant. Retrying the action checks its resource
permission again, even when the workflow is already running.

For [paginated lists](/reference/api/#list-order-and-pagination), the
continuation token is valid only for the same collection path, actor, and
authorization context. Changing JWT restrictions invalidates the continuation
token and returns `410 Gone` even if the new token still allows the route. The
`continue` token of the resource event stream is an exception: it stays valid,
and each request applies the caller's current permissions.

## Specialized Verbs

Most resources use the conventional `create`, `get`, `list`, `update`, and
`delete` verbs. The specialized verbs mean:

| Verb | Meaning |
|---|---|
| `archive` | Archive a connector. |
| `disconnect` | Disconnect one connection. |
| `disconnect_all` | Disconnect all connections for a connector. |
| `force_state` | Force a connector or connection into a lifecycle state. |
| `list/generations` | Read or list connector or ToolSet generation data. |
| `manage` | Mutate task-queue or workflow-monitoring state. |
| `proxy` | Send a request through a connection with its credentials injected. |
| `query` | Run an aggregate application-metrics query. |
| `replay` | Return original values for fields normally redacted as secrets. |
| `schema` | Read the application-metrics schema. |

The `secrets:replay` grant does not authorize a route by itself. It only
disables response redaction after the caller passes that route's normal
permission check, so grant it sparingly. The namespace dimension is not
evaluated for `secrets:replay`, `task_monitoring`, or `workflow_monitoring`.

## Tool permissions

Creating or updating a Tool requires `tools:create` or `tools:update` in the
Tool's namespace. The bound connection must be in that same namespace. Granting
`tools:update` lets an actor change what an executable Tool does, so treat it
as trusted administration.

`GET /agent/tools/{id}` and `POST /tools/{id}/_invoke` check the verbs declared
by the captured Tool revision on the `connections` resource, using the bound
connection's namespace and ID. At least one of those exact verbs must be
allowed by both the actor and any JWT restrictions. A missing Tool and a Tool
the authenticated caller cannot describe or invoke both return `404 Not Found`.
An authorized invocation with a stale `spec.expectedRevision` returns `409 Conflict`.

`GET /agent/tools` applies the same alias check to each matching Tool before
ranking and pagination. Search returns only permitted Tools. A request without
matching grants receives an empty page. Label and ToolSet selectors narrow
the authorized result set. Continuations bind the caller's permissions and
search options to the matching catalog.

`GET /agent/connections` returns the minimal identity for each connection
with a current permitted Tool or an effective `connections:proxy` grant.
`canProxy` reports the effective proxy grant. Connection management reads and
lists require their separate `connections:get` and `connections:list` grants.

For example, if a Tool declares `tool:read` and `tool:inspect`, granting the
actor only `tool:read` and the JWT only `tool:inspect` does not authorize it.
Granting both the same verb does. A broad administrator grant is still narrowed
by JWT restrictions.

A matching Tool alias is sufficient for its descriptor and invocation. Tool
management uses separate `tools` grants, and raw connection proxy requests
require a separate `connections:proxy` grant. In verb matching, `tool:*` is a
literal string and `*` is the wildcard.

See [Tool invocation](/reference/api/#tool-invocation) for the request and result
contract.

## ToolSet permissions

AuthProxy checks `toolsets` verbs in the ToolSet's namespace. A connection
selector may only select that namespace or its descendants. Generated Tools
use the same alias check as standalone Tools. Publishing with `toolsets:update`
changes what new matching connections install, so treat it as trusted
administration as well.

`GET /connections/{id}/toolsets` needs two checks. `connections:get` on the
connection authorizes the route. Each assigned ToolSet is then returned only if
the caller also has `toolsets:get` on that ToolSet's namespace and ID, which can
be an ancestor of the connection's namespace. ToolSets the caller cannot read are
left out, and the request still succeeds. The response reports installation
status only; it grants no Tool invocation.

`POST /connections/{id}/_migrateToolSetGeneration` requires
`connections:update` on the addressed connection and
`toolsets:list/generations` on the referenced ToolSet's namespace and ID.
Grant each verb in the namespace of its respective resource. These checks
apply whether the caller identifies the ToolSet by ID or by namespace and name.

`POST /toolsets/{id}/_refreshSource` requires `toolsets:update` on the ToolSet's
namespace and ID, including when it creates a draft for the source. For each
declared fetch with a `fetchConnectionRef`, it also
requires `connections:proxy` on the resolved connection's own namespace and ID.
The actor's permissions and any JWT restrictions must allow each check.
Each referenced connection must be in the `configured` lifecycle state.
AuthProxy checks the entire fetch plan before requesting source documents.
Fetches without a connection reference use direct HTTP attributed to the
ToolSet's namespace and the caller. Both types of fetch stop at the first
redirect response.

See [Authentication and Authorization](/security/authentication-and-authorization/)
for namespace matching, resource ID restrictions, actor permissions, and JWT
permission intersection.
