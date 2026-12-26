# AGENTS.md

This file provides guidance to coding agents when working with code in this repository.

## Project Overview

AuthProxy is an open-source, embeddable integration platform-as-a-service (iPaaS). It manages the connection lifecycle to 3rd party systems, allowing applications to call those systems through an authenticating proxy.

## Documentation

Read [`docs/AGENTS.md`](docs/AGENTS.md) before changing the root README or any
public documentation. The root `README.md` is a concise project landing page;
keep its substantive content focused on what AuthProxy is and why to use it,
the hosted demos, and the shortest developer quick start. Put conceptual,
integration, SDK, deployment, operations, security, reference, and detailed
development material in the Starlight site under `docs/src/content/docs/`.

`docs/src/content/docs/security/permission-resources-and-verbs.md` is the
canonical list of permission resource types and verbs. Whenever a permission
check is added, changed, or removed—including route `ForResource` /
`ForVerb(s)` checks and direct checks such as secret replay—update that table in
the same change.

## Code comments

- **Bias toward more explanatory comments when creating or changing code.**
  Help readers understand intent and behavior without tracing the implementation.
- Add doc comments to functions and methods, including unexported helpers,
  explaining what they do. Describe important inputs, results, side effects,
  error behavior, and assumptions when relevant.
- Document structs and other substantive types with the logical concept they
  represent, their role in the system, and important invariants. Comment fields
  whose meaning, units, ownership, or lifecycle need explanation.
- Use inline comments to explain non-obvious decisions, constraints, and
  algorithms. Keep comments concise and substantive rather than restating
  individual statements.
- When creating or changing tests, add short, usually one-line comments at
  meaningful steps explaining the setup, actions, and expected outcomes. Readers
  should be able to follow the scenario without reading the assertions directly.
  Group related assertions under a shared comment, and explain each transition
  in multi-step lifecycle or concurrency tests.
- Update comments alongside behavior changes. Follow the language's doc-comment
  conventions, including starting Go doc comments with the declared name.

## Workflow

### Preflight (required before commit)

```bash
./scripts/preflight.sh
```

This regenerates Swagger docs and checks the integration-tests module is consistent. Fix any failures before committing.

### Working with pull requests

- **Open PRs; do not merge them.** Cut a pull request for completed changes, but never merge a PR unless the user's prompt explicitly instructs you to do so.
- **Apply the issue's labels to the PR.** When opening a PR that closes a labelled issue, copy those labels onto the PR (e.g. `gh pr create --label "project:api-key"`). Keeps project-tracking views consistent and surfaces the PR in the same dashboards as the issue.
- **Tag the PR with the local clone it came from.** Several clones of this repo coexist on the same machine (`~/src/authproxy1`, `~/src/authproxy2`, …) and it's useful to know which one produced a given PR. Take the current directory's basename — if it matches `authproxy<N>` (single-digit suffix `0-9`) — and apply a `clone:authproxy<N>` label. Create the label first if it doesn't exist (`gh label create clone:authproxy<N> --color BFD4F2`). If the basename doesn't match the `authproxy<N>` pattern (e.g. a fork, a feature-named worktree), skip this label.
- **Respond to PR review comments after addressing them.** When you push a change that resolves a review comment, reply on the original comment thread describing what changed (link to the commit if useful). Don't leave the reviewer guessing whether their feedback landed.
- **Include screenshots in the PR description for UI changes.** Any PR that touches `ui/admin` or `ui/marketplace` should embed before/after (or empty/populated/edge-case) screenshots inline in the PR description so reviewers don't have to spin up a dev server to see what changed. Capture them via Chrome DevTools MCP — against a running dev server for page-level changes, or against Storybook (`yarn workspace @authproxy/admin storybook`) for component-level changes. **Prefer hosting the images outside the repo** — drag-and-dropping into the PR description on github.com produces `user-attachments` URLs that survive without polluting the repo. The fallback (when image hosting isn't available, e.g. for automated agents — GitHub doesn't expose `user-attachments` upload via REST) is to commit PNGs under `docs/screenshots/<branch-or-feature-name>/` and reference them from the PR description via `https://raw.githubusercontent.com/{owner}/{repo}/{branch}/docs/screenshots/...` URLs so they render in the description.

## Running locally

### Backend dependencies

```bash
# Data stores only (Postgres, Redis, SeaweedFS, ClickHouse)
docker compose up -d

# Full stack including the AuthProxy server
docker compose --profile server up -d

# Tear down everything (containers + volumes)
./scripts/teardown-docker.sh
```

### Run the server

```bash
go run ./cmd/server serve --auto-migrate --config=./dev_config/default.yaml --apply=./dev_config/default-resources.yaml --apply-actor=bobdole all
```

The final arg is the service to run: `admin-api`, `api`, `public`, `worker`, or `all`.

### Run the client proxy

```bash
# JWT-signing reverse proxy to the AuthProxy server itself (dev tool).
go run ./cmd/cli signing-proxy --enableLoginRedirect=true --proxyTo=api

# Connection-scoped streaming reverse proxy through /_proxyRaw.
go run ./cmd/cli proxy --connection cxn_xxx --upstream-base https://api.openai.com

# One-shot through curl or wget. Everything after `curl`/`wget` is
# forwarded to the tool verbatim; all ap proxy flags must come before it.
go run ./cmd/cli proxy --connection cxn_xxx curl https://api.openai.com/v1/models
go run ./cmd/cli proxy --connection cxn_xxx wget https://api.openai.com/files/big.bin -O out.bin
```

### Other useful commands

```bash
# Print all routes
go run ./cmd/server routes --config=./dev_config/default.yaml
```

### Frontend

Node + yarn pinned via Volta (versions in `package.json`).

```bash
volta install node && volta install yarn
yarn install
yarn workspace @authproxy/marketplace dev
yarn workspace @authproxy/admin dev
```

### Monitoring tools

```bash
# RedisInsight — also available via docker-compose's "tools" profile (port 5540)
docker run -d --name redisinsight -p 5540:5540 -v redisinsight:/data --network authproxy redis/redisinsight:latest

# Asynqmon (background-task dashboard)
docker run --rm -d --name asynqmon --network authproxy -p 8090:8080 hibiken/asynqmon --redis-addr=redis-server:6379

# Asynq CLI
go install github.com/hibiken/asynq/tools/asynq@latest && asynq dash
```

## Architecture

### Service ports (defaults from `dev_config/default.yaml`)

| Service | Port | Role |
|---|---|---|
| `public` | 8080 | OAuth callbacks, marketplace |
| `api` | 8081 | Core API for application integration |
| `admin-api` | 8082 | Administrative API + UI |
| `worker` | 8083 (health) | Background-task processor (Asynq) |

All services are coordinated through the `cmd/server` entrypoint using the service-based architecture in `internal/service/`.

### Layering

- `internal/core` is the business-logic layer — fully hydrated models on top of the database and Redis.
- **Other packages should depend on `internal/core/iface` (interfaces) rather than `internal/core` directly.** This is the main layering rule that's easy to violate accidentally.
- Auth methods live under `internal/auth_methods/{oauth2,no_auth,…}` and import `internal/core/iface`, never `internal/core` directly (avoid cycles).

### Database

- Two providers supported: **SQLite** (default for dev) and **PostgreSQL**. Schemas must stay in sync.
- Per-package guide with deeper conventions: [`internal/database/AGENTS.md`](internal/database/AGENTS.md). Read it before touching migrations, models, or the DB interface.
- **Every resource publishes resource change events.** Each write to a resource (actor, connection, connector, key, namespace, rate limit, ToolSet, Tool, or any new one) records its change in the `resource_changes` outbox in the same transaction, using the shared kinds and aspects, even when nothing subscribes to that kind yet. See "Resource Change Events" in [`internal/database/AGENTS.md`](internal/database/AGENTS.md).

### Auth

`internal/apauth/` is where authentication lives — `apauth/core` (request auth + actor types), `apauth/service` (validators, redirects), `apauth/jwt` (signing/verification), `apauth/tasks` (background work). Session JWTs are signed with keys configured under `system_auth.jwt_signing_key`.

### Background tasks

Asynq, fronted by `internal/apasynq` (testable interface) with API-exposed wrappers in `internal/tasks`. Tasks are registered through `service.RegisterTasks` and periodic tasks come from `service.GetCronTasks`.

### Configuration

YAML-based, loaded from `internal/schema/config`. Dev configs in `dev_config/`. Connector definitions support three auth types: **OAuth2**, **API Key** (placements: `bearer`, `header`, `query`, `basic`), and **NoAuth**. Connectors can declare **probes** to validate connection health.

### Schema packages

Schema ownership lives under `internal/schema`; read `internal/schema/AGENTS.md` before moving API or resource contract types. REST-managed resources belong under `internal/schema/resources/...`, configuration syntax belongs under `internal/schema/config`, auth/JWT-specific types belong under `internal/schema/auth`, and shared primitives belong under `internal/schema/common`. Resource packages must not import `internal/schema/api`.

### Other packages worth knowing

- `internal/apctx` — request context with correlation ids, an injectable clock, and value-applier helpers. Use `apctx.GetClock(ctx)` instead of `time.Now()` in any code under test. Tests that compare a write's result with stored timestamps need a sub-microsecond fixed clock; see "Timestamp Precision" in [`internal/database/AGENTS.md`](internal/database/AGENTS.md).
- `internal/encrypt` + `internal/encfield` — AES-GCM encryption for `EncryptedField` columns. The re-encryption registry (`internal/database/reencrypt_registry.go`) drives key-rotation jobs over registered encrypted columns.
- `internal/request_log` — structured HTTP request/response logging with sensitive-data redaction.
- `internal/httpf` — HTTP client factory with mock support and OpenTelemetry instrumentation.
- `internal/aptelemetry` — bootstrap and shared helpers for OpenTelemetry (`New`, `NoopProviders`, `LabelProjector`). All services route through this package; no other code should construct OTel providers directly.

### List pagination and continuation conventions

Full public reference: [`docs/src/content/docs/reference/api.md`](docs/src/content/docs/reference/api.md#list-order-and-pagination). Rules for every paginated API endpoint, SDK, CLI, UI caller, and doc:

- **Use `continue` everywhere on the wire and in public text.** Responses return the opaque token in `metadata.continue` (omitted when exhausted on ordinary lists; the resource event stream keeps its own `metadata.caughtUp` semantics). Clients send it back as `?continue=<url-encoded-token>`. Never add or accept a `cursor` query parameter or `cursor` SDK option.
- **Public terminology is "continuation token" / "continue token", never "cursor".** Swagger annotations, public docs, and HTTP error messages must name `continue` (e.g. `"invalid continue token"`, `"continue token is stale; restart the list"`). Internal Go helpers and methods (such as `pagination.MakeCursor` and `List*FromCursor`) may keep internal `cursor` names, but never leak `"cursor"` into API responses.
- **Distinguish stale tokens (`410 Gone`) from invalid tokens (`400 Bad Request`).**
  - Collection, metrics, and monitoring routes rely on `pagination.WithCursorScope` (attached by `internal/apauth/service` middleware) to bind tokens to `owner + path` separately from `PermissionFingerprint` (`list:v2:`). Agent discovery endpoints bind `ActorID`, `ScopeFingerprint`, `QueryFingerprint` (excluding `limit`), and `CatalogFingerprint` directly.
  - Return **HTTP `410 Gone`** (via `continueTokenError`, `httperr.Gone`, `pagination.ErrStaleCursor`, or `coreiface.ErrStaleContinuation`) when an authentic token for the same caller and endpoint is stale because permissions, JWT restrictions, actor metadata, or the visible catalog changed, so clients know to restart the list. Document `@Failure 410 {object} ErrorResponse` in Swagger annotations.
  - Return **HTTP `400 Bad Request`** for malformed, corrupted, legacy/unbound, foreign-actor, cross-endpoint, or query-mismatched tokens. Never leak `items` or `metadata.continue` in error responses.
- **Allow per-request `limit` overrides, defaulting back to the original `limit`.**
  - Ordinary collection lists encode filters, ordering, and original page size in the encrypted token and ignore new filters/`orderBy` on subsequent pages. (Agent discovery endpoints require repeating non-`limit` search options and reject mismatches with `400`.)
  - Accept `?limit=<n>` alongside `?continue=...` to override the page size for that request only, rejecting non-positive values (`limit < 1`) with `400 Bad Request`.
  - Implement overrides with `OverrideLimit(int32)` backed by an unserialized (`json:"-"`) override field so the next continuation token still stores the **original** `limit` from the first request; omitting `limit` on a later page defaults back to that original value.
  - For offset-paged backends that can silently skip undecodable entries (such as Asynq), advance the continuation offset by the requested slot range (`offset + pageSize`) rather than `len(items)` and read disjoint aligned pages so short/empty pages never loop or drop neighboring items.

### Telemetry conventions

Full reference: [`docs/src/content/docs/operations/telemetry.md`](docs/src/content/docs/operations/telemetry.md). Day-to-day rules when adding instrumentation:

- **Config lives in one place.** The `telemetry:` block in `internal/schema/config` is the only knob — there is no per-package toggle. It is **off by default**, endpoint-gated (an empty `exporter.endpoint` falls through to no-op providers), and signals can be toggled independently under `telemetry.signals`.
- **Use the existing instrumented wrappers** rather than wiring providers yourself:
  - HTTP server: the Gin middleware is registered globally in each service — no per-route work.
  - Outbound HTTP: `internal/httpf` clients are already instrumented (otelhttp roundtripper + span attributes); call sites get tracing for free.
  - Database: open SQL handles via `database.OpenInstrumentedSQL` / `database.OpenInstrumentedConnector` (used by both `internal/database` and `internal/request_log`).
  - Redis: hook installation is shared in `internal/apredis`.
  - Asynq: middleware is registered by `service.RegisterTasks`; periodic tasks come through `PeriodicTaskManager`.
  - Logs ↔ traces: `internal/aplog` uses the `otelslog` bridge — emit normal `slog` records and trace/span IDs are attached automatically.
- **Labels are projected, never re-merged.** Spans and metrics read the already-resolved label set from `RequestInfo.Labels` (the namespace → connector → connection → request snapshot). Use `aptelemetry.LabelProjector` with the configured allowlists rather than reading raw label maps. Two independent allowlists govern span attributes vs. metric dimensions; metric allowlists should stay tight to control cardinality.
- **Health / readiness endpoints are excluded by default** so dashboards aren't drowned in liveness probes. If you add a new high-volume system endpoint, decide whether to exclude it explicitly.
- **Tests use in-memory exporters.** Pull spans/metrics with `tracetest` + a `ManualReader`; never dial a real collector from unit tests.

## Client configuration

Full CLI reference: [`docs/src/content/docs/development/cli.md`](docs/src/content/docs/development/cli.md). The short version: the CLI looks for `~/.authproxy.yaml`:

```yaml
admin_username: bobdole
admin_private_key_path: /path/to/private/key
server:
  api: http://localhost:8081
```

## Key concepts

- **Connector** — YAML definition of how to authenticate to a 3rd-party service (auth type + setup flow + probes).
- **Connection** — runtime instance of a Connector, owned by an Actor, with encrypted credentials.
- **Actor** — user or service principal that owns connections; carries permissions.
- **Namespace** — hierarchical grouping for multi-tenancy (`root/...`).
