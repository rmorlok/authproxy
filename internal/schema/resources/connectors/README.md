# Connector Resource Schema

This package separates the generation-addressed `Connector` resource from its provider-only `ConnectorDefinition`. Resource identity, generation, labels, annotations, release intent, and observed state belong in the resource envelope. Only `spec.definition` is encrypted in the connector-generation database column and included in the semantic definition hash.

```yaml
apiVersion: authproxy.net/v1alpha1
kind: Connector
metadata:
  id: cxr_google0123456789
  name: google-drive
  namespace: root
  generation: 3
  labels:
    category: productivity
  annotations:
    example.com/owner: integrations
spec:
  release:
    desiredState: primary
  definition:
    displayName: Google Drive
    logo:
      publicUrl: https://example.com/google-drive.png
    description: Connect Google Drive
    auth:
      type: no-auth
status:
  state: active
  release:
    state: primary
```

`status.state` reports the logical connector's lifecycle across all generations.
A primary generation makes the connector `active` and available in the marketplace.
Without a primary, a connector with a draft is `draft`, even if older generations
are still active. Otherwise it is `archived`. During cleanup, `destroying` and
`destroyed` take precedence over the generation states.

`status.release.state` describes the selected generation. To list available
connectors, use `GET /api/v1/connectors?state=active`. To select the published
generation of a specific connector, use
`GET /api/v1/connectors/{id}/generations?state=primary`.

Configuration may use `metadata.id` or `metadata.name` to identify a connector and may set `metadata.generation` explicitly. Configuration and API writes must omit the server-owned `status`. Connector API create and response bodies use `Connector` directly, while updates use the presence-aware `ConnectorPatch`. Endpoint-specific lifecycle actions live in `internal/schema/api`.

Connector-author setup-flow guidance lives in [`docs/src/content/docs/integration/connector-setup-flow.md`](../../../../docs/src/content/docs/integration/connector-setup-flow.md). Shared predicate behavior for setup steps, OAuth scopes, and probes lives in [`docs/src/content/docs/integration/connector-predicates.md`](../../../../docs/src/content/docs/integration/connector-predicates.md).

`GenerationPolicy()` supplies the registry with Connector-specific lifecycle
rules: draft generations are editable, primary is the selected published state,
and active/archived are historical. It preserves explicit publication intent,
selects drafts or newest clone sources, and handles the logical endpoint's
release-only primary shortcut. HTTP reads and three-way reconciliation remain
outside this package. Policy functions do not mutate resources or input patches.
