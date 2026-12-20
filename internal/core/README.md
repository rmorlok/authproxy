# Core

This package implements the central business logic of auth proxy for managing connectors and connections. This
package wraps the database and redis to efficiently load fully hydrated models that expose method for interacting with
the system that will handle appropriate logging an event queuing for background notifications and tasks.

Generally speaking, other packages should not take dependencies on core directly, but rather take dependencies on its
`iface` subpackage that exposes the core interfaces as well as some of the data model used by those interfaces.

Kubernetes-style `ObjectReference` values are resolved through the typed
`Resolve<Resource>Reference` methods. Database resolution establishes the
logical resource identity; core is responsible for domain conversion and
hydration, such as selecting a connector definition generation or loading the
connector generation pinned by a connection.

## Standalone Tool publication

Creating or updating a standalone JavaScript Tool compiles its source and schemas,
then checks initialization with the helper library from its connection's pinned
connector generation. For example, a connector can define:

```javascript
function apiVersion() { return "v2"; }
```

A Tool can call that pure helper during initialization:

```javascript
const path = "/" + apiVersion() + "/customers";
async function execute(params, context) {
    const response = await context.connections[0].fetch(
        context.connections[0].cfg.apiBase + path);
    return response.json();
}
```

Publication initializes the library and Tool, including queued microtasks, but
does not call `execute`. Arguments, connection configuration, credentials, HTTP,
and authored logging are unavailable. A connection can still be in setup or
disabled; execution checks readiness separately.

The fixed publication profile admits 256 KiB of combined Tool and helper source.
Helper preparation has a five-second allowance; initialization then gets up to
five seconds, with finite stack and native work/allocation budgets. Authored caps
can lower initialization limits without shortening dependency loading. Preparation
timeouts remain internal errors, while an initialization timeout rejects the Tool.
`tools.invocation` controls the separate execution profile. Synchronous compilation
is checked for cancellation after it returns; the schema compiler still needs a
work bound. A validation failure writes no revision. A successful update becomes
active immediately, while earlier revisions remain inspectable.

Explicit ToolSet JavaScript templates have two validation stages. Publishing a
generation compiles each template's source and schemas without initializing code:
there is no single connection from which to select helpers. The example above
can therefore be published even though `apiVersion()` comes from a connector.

Before installing an inventory, core validates each JavaScript template with that
connection's pinned helper library using the same no-I/O profile as standalone
publication. An incompatible template leaves the entire binding pending without
retrying the queue task; other matching connections can still install. Storage
failures and connector-generation changes still request retries. Existing installed
bindings keep their generation when a new primary is published.

Connector-generation migration schedules a fresh pass for pending bindings in a
separate retryable workflow activity. Repairing the connector's helpers can then
install those bindings without editing the ToolSet. A daily reconciliation sweep
also retries pending installations. While a binding is pending, storage records
which ToolSet and connector generations failed validation and when the failure
was first recorded. Successful installation clears that record. The API
reports `TemplateValidationFailed` while the observation matches the current
selector, primary release, and configured connection's connector generation.

The prepared inventory captures the connector ID and generation used for
validation. Storage locks and rechecks these before commit, so migration makes
the job retry from fresh state. It does not compare connector definitions: draft
edits, administrative force-state edits within a generation, and key re-encryption
do not invalidate preparation. Administrators accept the compatibility risk of
changing helpers without changing the generation. No resolved connection
configuration is stored in the generated definition.

## Tool execution policy

Core translates `tools.invocation` configuration into complete operator limits
for the HTTP and JavaScript Tool executors. Omitted settings receive finite
defaults, explicit invalid values fail, and compiled policies retain values
rather than configuration pointers. Each executor then lowers selected limits
with the captured Tool's authored caps.

JavaScript Tools have separate source and combined-input limits from HTTP
response transforms. They also bound each request and the number of pending
fetch/body-read operations. The cumulative native work and allocation budgets
scale with admitted argument, VM, and HTTP data; all operations share the same
remaining allowances. See the [configuration reference](../../docs/src/content/docs/reference/configuration.md#tool-invocation-limits)
for fields, defaults, and accounting formulas.

The private `invokeTool` path authorizes one captured revision, selects its HTTP
or JavaScript policy, and prepares the matching connection. Both executors retain
the deadline started before preparation. A JavaScript Tool uses the helper
library from that same pinned connector generation and receives exactly one
connection capability; global direct `fetch` is absent.

For example, a customer lookup can call a connector's `customerPath(id)` helper,
read a customer through `context.connections[0].fetch(...)`, and then write an
audit record through the same connection. Both requests keep the captured actor
and connection attribution. Per-call labels still select the configured HTTP
middleware. Changing a Tool or connector after admission does not replace the
captured code or configuration during that call.

Library and Tool initialization run once in the execution VM before outbound
requests are enabled. Readiness failures return bounded `notStarted` results;
execution failures after a possible send preserve `mayHaveExecuted`. Caller
cancellation returns a Go error, while an authored/operator timeout can return a
safe Tool failure using the original caller context. Compilation and dependency
diagnostics remain internal errors.

This is an internal composition point. Public invocation still requires the
schema-evaluation work bound tracked in [#948](https://github.com/rmorlok/authproxy/issues/948).

## Tool descriptors

The internal `DescribeTool` operation uses the same Tool verb check as invocation.
For example, an actor and JWT that both grant `tool:contacts.read` on the bound
connection can describe the Tool with that verb. The descriptor identifies the
captured Tool revision and connection, and includes the installed ToolSet
generation for a generated Tool.

Full detail returns the captured input and output schemas. `compact` removes
schema descriptions and examples where safe while retaining validation
constraints and literal values. Use `none` for just the descriptor metadata.
Tool descriptions are normalized to one line and capped at
512 characters. Authored behavioral hints carry administrator provenance.
Readiness checks the connection lifecycle and the pinned connector's HTTP
support. Probe health is a separate observation, so an unhealthy connection
can have a ready Tool.

Tool search candidate scans read metadata in batches. They use JWT restrictions
when present, or actor permissions otherwise, to narrow database reads. A
candidate reaches search only when the actor and JWT restrictions allow the
same Tool verb on its connection. The scan continues through batches with no
authorized candidates. Descriptor projection checks permissions again on the
captured revision because the Tool may have changed since the scan.
The optional `toolSetId` filter selects generated Tools by their installed
binding's ToolSet identity. It combines with the label selector and permissions.

The search ranker matches case-insensitive word prefixes in the Tool's name,
description, keywords, and labels. For example, `calendar europe` can match a
Tool named `list-calendar-events` with the label `region=europe`. Name matches
carry the most weight, followed by description, keyword, and label matches.
Whole words score higher than prefixes in the same field. Every query word must
match, and repeating a word adds no weight. Reserved `apxy/` labels are
available through label selectors.

Keywords come from the Tool's `agent.authproxy.net/keywords` annotation.
The scan projects this one annotation when it contains at most 1024 bytes of
valid UTF-8 text. For example, `appointments meetings scheduling` lets agents
find the calendar Tool using those words.

Full `DescribeTool` responses can include `usage` and `examples` from the
authorized Tool's `agent.authproxy.net/usage` and `agent.authproxy.net/examples`
annotations. The snapshot reads only those keys, with 2 KiB and 8 KiB limits.
Examples are preserved as raw JSON argument objects. Invalid optional values
are omitted independently. Search pages use the shared descriptor projection
without this additional metadata.

The ranker inspects up to 4 KiB of each description and accepts up to 512 bytes and
16 distinct words per query. It keeps a bounded batch in the selected order.
By default an empty query lists by Tool ID ascending and a text search ranks by
relevance descending. `orderBy` supports ID, creation time, update time, and
relevance. Timestamp ties use Tool ID in the same direction. Relevance ties
use ascending Tool ID and relevance requires a nonblank query.

The internal descriptor search retains up to the requested page limit plus one
lookahead result. It ranks the authorized metadata first and projects a
descriptor only when the candidate could enter that batch. Each projection
reauthorizes the captured revision and verifies its name, binding, labels,
description, and keywords against the candidate. If a Tool changes during the
scan, a later search can include its new metadata. Ready Tools fill the batch by
default. `includeUnavailable` also allows descriptors with other readiness
states, while probe health remains a separate observation.
If a Tool or its connector definition cannot be decrypted or decoded, the
search logs the affected Tool and continues filling the batch. Context errors
and unexpected database read errors stop the search.

`SearchTools` returns one descriptor page and an encrypted continuation when
there is a further eligible result. Repeat the original query with the
continuation. Omitted schema, limit, and ordering values use their normalized
defaults, so explicitly supplying those defaults can resume a cursor.

The continuation binds the principal, actor grants and template metadata, JWT
restrictions, query options, and matching catalog. The catalog fingerprint
covers authorized matching candidates, including revisions, ranking metadata,
installed ToolSet generations, and connection state and connector pins. A
changed fingerprint requires a fresh search. Probe health and captured
descriptor readiness are evaluated on each request.

`ListAgentConnections` provides unique connection identities for callers with
at least one permitted current Tool or an effective `connections:proxy` grant.
For example, a caller who can invoke a calendar Tool but lacks proxy permission
sees its connection with `canProxy: false`. Another connection with proxy
permission but no published Tools appears with `canProxy: true`. Tool grants are
checked against the captured executable definition, and proxy grants are
checked against the connection's namespace and ID. Connection readiness does
not affect visibility or the proxy permission flag.

The service scans these two sources in bounded batches and retains only the
next unique ID-ordered page plus one lookahead connection. Its encrypted
continuations bind the page size, caller permissions and authorized evidence
from both scans. A change to permitted evidence, such as a renamed connection
or a removed granting Tool, requires a fresh listing. No connection config,
credentials, or Tool source appears in the returned summaries.
