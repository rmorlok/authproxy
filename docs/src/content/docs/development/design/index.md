---
title: Design notes
---

These pages preserve implementation plans, migrations, and known product gaps.
They are contributor context, not stable user-facing contracts.

- [Shared bounded JavaScript execution](/development/design/bounded-javascript/) —
  proposed reusable `internal/apjs` runtime, supplied connection capabilities,
  optional direct HTTP, shared budgets, and domain result adapters.
- [Tools, ToolSets, and agent access](/development/design/tools-and-toolsets/) —
  proposed connection-bound execution, published ToolSet generations, live MCP
  catalogs, agent discovery and CLI, and Python LangGraph integration.
- [Kubernetes-style resource API migration](/development/design/kubernetes-resource-api/) —
  accepted target contract, route and payload inventory, deliberate protocol
  exceptions, and feature-branch sequencing for the breaking v1 migration.
- [OAuth provider identity changes](/development/design/oauth-provider-identity/) — current gap
  and target behavior for enforcing a stable provider account during
  reauthentication.
- [Resource change events](/development/design/resource-change-events/) —
  proposed registry of resource change subscribers and a transactional outbox
  that delivers changes durably, replacing direct cross-resource calls.
- [Resource event API](/development/design/resource-event-api/) — proposed
  ordered, resumable stream of resource changes for host applications, with
  its own permission and namespace scoping.
- [Destroying connectors and namespaces](/development/design/namespace-deletion/) —
  proposed lifecycle actions, task polling, recursive authorization and
  workflow coordination with resource change subscribers.
- [Unified key-model migration](/development/design/key-model-migration/) — migration history,
  data model, provider behavior, and implementation sequencing for logical
  keys and data-encryption keys.

Stable behavior belongs in the public concept, integration, operations, or
security guides. Move a design note into those sections only after the behavior
has shipped and the page has been rewritten as user documentation.
