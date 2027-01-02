package iface

import (
	"context"
	"time"

	"github.com/hibiken/asynq"
	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	cfgschema "github.com/rmorlok/authproxy/internal/schema/config"
	actorschema "github.com/rmorlok/authproxy/internal/schema/resources/actor"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	keyschema "github.com/rmorlok/authproxy/internal/schema/resources/key"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	nschema "github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	rlschema "github.com/rmorlok/authproxy/internal/schema/resources/rate_limit"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/tasks"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
)

type ConnectorGenerationId = database.ConnectorGenerationId

type ConnectorLifecycleOptions struct {
	Timeout time.Duration
}

type ConnectionDisconnectOptions struct {
	Timeout time.Duration
}

type ConnectionMigrationOptions struct {
	TargetGeneration uint64
	Timeout          time.Duration
}

type ConnectionMigrationTask struct {
	TaskInfo         *tasks.TaskInfo
	ConnectionID     apid.ID
	SourceGeneration uint64
	TargetGeneration uint64
}

type ActorNotification struct {
	Notification database.Notification
	Viewed       bool
	CanAction    bool
}

// C is the interface for the core service that implements primary business
// logic and binds the system together.
type C interface {
	/*
	 *
	 * Migration
	 *
	 */

	// Migrate migrates all resources defined in config file into the databases
	// within the system, invoking appropriate events, lifecycle hooks, etc.
	Migrate(ctx context.Context) error

	/*
	 * Object references
	 */

	// ResolveActorReference resolves an Actor by immutable ID or namespace/name.
	ResolveActorReference(ctx context.Context, reference meta.ObjectReference) (Actor, error)

	// ResolveConnectionReference resolves and fully hydrates a Connection.
	ResolveConnectionReference(ctx context.Context, reference meta.ObjectReference) (Connection, error)

	// ResolveConnectorReference resolves and hydrates a Connector. An explicit
	// generation selects that definition generation; otherwise the primary generation
	// is returned.
	ResolveConnectorReference(ctx context.Context, reference meta.ObjectReference) (Connector, error)

	// ResolveKeyReference resolves a Key by immutable ID or namespace/name.
	ResolveKeyReference(ctx context.Context, reference meta.ObjectReference) (Key, error)

	// ResolveNamespaceReference resolves a Namespace by canonical path or by
	// parent namespace and name.
	ResolveNamespaceReference(ctx context.Context, reference meta.ObjectReference) (Namespace, error)

	// ResolveRateLimitReference resolves a RateLimit by immutable ID or
	// namespace/name.
	ResolveRateLimitReference(ctx context.Context, reference meta.ObjectReference) (RateLimit, error)

	/*
	 *
	 * Connectors
	 *
	 */

	// GetConnectorGeneration returns the specified generation of a connector.
	GetConnectorGeneration(
		ctx context.Context,
		id apid.ID,
		generation uint64,
	) (Connector, error)

	// GetConnectorGenerations Retrieves multiple connector generations at once.
	GetConnectorGenerations(
		ctx context.Context,
		requested []ConnectorGenerationId,
	) (map[ConnectorGenerationId]Connector, error)

	// GetConnectorGenerationForState returns the most recent generation of the
	// connector for the specified state.
	GetConnectorGenerationForState(
		ctx context.Context,
		id apid.ID,
		state database.ConnectorGenerationState,
	) (Connector, error)

	// ListConnectorsBuilder returns a builder to allow the caller to list
	// connectors matching certain criteria.
	ListConnectorsBuilder() ListConnectorsBuilder

	// ListConnectorsFromCursor continues listing connectors from a cursor to
	// support pagination.
	ListConnectorsFromCursor(
		ctx context.Context,
		cursor string,
	) (ListConnectorsExecutor, error)

	// ListConnectorGenerationsBuilder returns a builder to allow the caller to
	// list connector generations matching certain criteria.
	ListConnectorGenerationsBuilder() ListConnectorGenerationsBuilder

	// ListConnectorGenerationsFromCursor continues listing connector generations from
	// a cursor to support pagination.
	ListConnectorGenerationsFromCursor(
		ctx context.Context,
		cursor string,
	) (ListConnectorGenerationsExecutor, error)

	// CreateConnector creates a logical connector and its first generation from
	// the canonical resource envelope.
	CreateConnector(
		ctx context.Context,
		resource *cschema.Connector,
	) (Connector, error)

	// UpdateConnector applies a resource patch at the logical connector
	// boundary. Definition changes create or update the draft generation.
	UpdateConnector(
		ctx context.Context,
		id apid.ID,
		patch *cschema.ConnectorPatch,
	) (Connector, error)

	// CreateConnectorGeneration creates the next sequential generation. A nil
	// resource clones the newest generation as a draft.
	CreateConnectorGeneration(
		ctx context.Context,
		id apid.ID,
		resource *cschema.Connector,
	) (Connector, error)

	// UpdateConnectorGeneration applies a resource patch to one draft generation.
	UpdateConnectorGeneration(
		ctx context.Context,
		id apid.ID,
		generation uint64,
		patch *cschema.ConnectorPatch,
	) (Connector, error)

	// UpdateConnectorName renames a logical connector without changing its
	// definition-generation history.
	UpdateConnectorName(
		ctx context.Context,
		id apid.ID,
		name scommon.ResourceName,
	) error

	// CreateDraftConnectorGeneration creates a new draft generation for an existing
	// connector. Returns ErrDraftAlreadyExists if a draft generation already
	// exists.
	CreateDraftConnectorGeneration(
		ctx context.Context,
		id apid.ID,
		definition *cschema.ConnectorDefinition,
		labels map[string]string,
		annotations map[string]string,
	) (Connector, error)

	// UpdateDraftConnectorGeneration updates an existing draft generation. Returns
	// ErrNotDraft if the generation is not in draft state.
	UpdateDraftConnectorGeneration(
		ctx context.Context,
		id apid.ID,
		generation uint64,
		definition *cschema.ConnectorDefinition,
		labels map[string]string,
		annotations map[string]string,
	) (Connector, error)

	// GetOrCreateDraftConnectorGeneration returns the existing draft generation, or
	// creates a new one by cloning the latest generation.
	GetOrCreateDraftConnectorGeneration(
		ctx context.Context,
		id apid.ID,
	) (Connector, error)

	// DisconnectConnectorConnections starts or joins the workflow that
	// disconnects all connections for a connector. Authorize every request.
	DisconnectConnectorConnections(
		ctx context.Context,
		id apid.ID,
		opts ConnectorLifecycleOptions,
	) (taskInfo *tasks.TaskInfo, err error)

	// ArchiveConnector starts a workflow that archives a connector after
	// disconnecting its connections.
	ArchiveConnector(
		ctx context.Context,
		id apid.ID,
		opts ConnectorLifecycleOptions,
	) (taskInfo *tasks.TaskInfo, err error)

	// DestroyConnector starts or joins the workflow that disconnects all
	// connections, archives generations and soft-deletes the connector.
	// Authorize every request, including retries of an active destruction.
	DestroyConnector(
		ctx context.Context,
		id apid.ID,
		opts ConnectorLifecycleOptions,
	) (taskInfo *tasks.TaskInfo, err error)

	/*
	 *
	 * Connections
	 *
	 */

	// DisconnectConnection disconnects a connection. This is a state transition
	// that queues work to do any cleanup with the 3rd party.
	DisconnectConnection(
		ctx context.Context,
		id apid.ID,
		opts ConnectionDisconnectOptions,
	) (taskInfo *tasks.TaskInfo, err error)

	// MigrateConnectionGeneration starts a durable workflow that migrates a single
	// connection to another generation of the same connector.
	MigrateConnectionGeneration(
		ctx context.Context,
		id apid.ID,
		opts ConnectionMigrationOptions,
	) (*ConnectionMigrationTask, error)

	// AbortConnection aborts an in-progress connection setup, revoking any
	// credentials and deleting the connection. Only valid for connections with
	// a non-null setup_step.
	AbortConnection(ctx context.Context, id apid.ID) error

	// GetConnection returns a connection by ID. This connection has the full
	// connection generation details in it.
	GetConnection(ctx context.Context, id apid.ID) (Connection, error)

	// CreateConnection creates a new connection.
	CreateConnection(
		ctx context.Context,
		namespace string,
		name scommon.ResourceName,
		labels map[string]string,
		annotations map[string]string,
		c Connector,
	) (Connection, error)

	// UpdateConnectionName renames a connection addressed by immutable ID.
	UpdateConnectionName(
		ctx context.Context,
		id apid.ID,
		name scommon.ResourceName,
	) (Connection, error)

	// UpdateConnection applies the canonical metadata-only Connection patch.
	// Connector generation and setup state changes use their dedicated actions.
	UpdateConnection(
		ctx context.Context,
		id apid.ID,
		patch *connectionschema.ConnectionPatch,
	) (Connection, error)

	// ListConnectionsBuilder returns a builder to allow the caller to list
	// connections matching certain criteria.
	ListConnectionsBuilder() ListConnectionsBuilder

	// ListConnectionsFromCursor continues listing connections from a cursor to
	// support pagination.
	ListConnectionsFromCursor(
		ctx context.Context,
		cursor string,
	) (ListConnectionsExecutor, error)

	InitiateConnection(
		ctx context.Context,
		req InitiateConnectionRequest,
	) (ConnectionSetupResponse, error)

	// EnqueueVerifyConnection enqueues a background task to run all probes for
	// a connection as part of the verify step of the setup flow. The task
	// advances the connection's setup step based on the outcome.
	EnqueueVerifyConnection(ctx context.Context, id apid.ID) error

	// RunProbe synchronously invokes a single probe against a connection and
	// records the outcome against the connection's health-state counters — the
	// same code path the periodic asynq probe task takes, just inline. Returns
	// the probe's invocation error (or nil on success). Used by integration
	// tests that need deterministic probe execution and by future callers that
	// want to nudge a probe sooner than its next scheduled tick.
	RunProbe(ctx context.Context, connectionId apid.ID, probeId string) error

	// RunVerifyConnection synchronously runs every probe declared on the
	// connection's connector and advances setup_step based on the outcome — the
	// same code path the asynq verify task takes, just inline. Used by
	// integration tests that drive the setup lifecycle without a background
	// worker. Returns asynq.SkipRetry for non-recoverable shapes (connection
	// not found, no longer in verify phase); other errors propagate unwrapped.
	RunVerifyConnection(ctx context.Context, connectionId apid.ID) error

	// EnqueueProbeNow schedules an immediate one-shot probe run for every probe
	// configured on the connection. Used by the proxy's 401/403 detection path
	// to cut detection lag from the configured probe interval to ~immediate
	// when an upstream signals a credential failure on a user-initiated
	// request. Per-(connection, probe) throttling caps the rate of enqueues so
	// a 401 storm does not pile up tasks. Best-effort: errors are logged but do
	// not surface to the caller, since the caller's response is already on its
	// way.
	EnqueueProbeNow(ctx context.Context, connectionId apid.ID) error

	// RetryConnectionSetup resets a connection that is in the verify_failed
	// terminal state so the user can try setup again — either restarting
	// preconnect forms, or re-initiating OAuth if the connector has no
	// preconnect steps. Returns the initial setup step response for the retry.
	RetryConnectionSetup(
		ctx context.Context,
		id apid.ID,
		returnToUrl string,
	) (ConnectionSetupResponse, error)

	// ReauthConnection re-runs the credential-collection portion of setup
	// against an existing Ready connection. Used for user-driven credential
	// rotation (manual "Re-authenticate") and for the recovery path on an
	// unhealthy connection. For api-key, returns the credentials form with no
	// prior values pre-filled; on submit, InsertApiKeyCredential rotates the
	// row in-place (the existing row is soft-deleted in the same transaction).
	// For OAuth2, re-issues preconnect:0 if defined, otherwise re-initiates the
	// OAuth redirect. The connection's State remains Ready throughout; only
	// setup_step is reset and re-driven.
	ReauthConnection(
		ctx context.Context,
		id apid.ID,
		returnToUrl string) (ConnectionSetupResponse, error)

	/*
	 *
	 * Notifications
	 *
	 */

	// ListActorNotifications returns actor-visible notifications with actor-
	// specific viewed/action state. Results are cached by actor and permission
	// fingerprint.
	ListActorNotifications(
		ctx context.Context,
		ra *authcore.RequestAuth,
		opts database.ListNotificationsOptions,
	) ([]ActorNotification, error)

	// MarkActorNotificationViewed records viewed state for the authenticated
	// actor after checking that the actor can see the notification.
	MarkActorNotificationViewed(
		ctx context.Context,
		ra *authcore.RequestAuth,
		id apid.ID,
	) error

	// MarkActorNotificationsViewed records viewed state for multiple
	// authenticated-actor-visible notifications.
	MarkActorNotificationsViewed(
		ctx context.Context,
		ra *authcore.RequestAuth,
		ids []apid.ID,
	) error

	/*
	 *
	 * Actors
	 *
	 */

	// GetActor returns an actor by immutable ID.
	GetActor(ctx context.Context, id apid.ID) (Actor, error)

	// GetActorByExternalId returns an actor by external identity in a namespace.
	GetActorByExternalId(ctx context.Context, namespace, externalID string) (Actor, error)

	// CreateActor creates a canonical Actor resource.
	CreateActor(ctx context.Context, resource *actorschema.Actor) (Actor, error)

	// UpdateActor applies a presence-aware canonical Actor patch.
	UpdateActor(ctx context.Context, id apid.ID, patch *actorschema.ActorPatch) (Actor, error)

	// DeleteActor soft deletes an actor.
	DeleteActor(ctx context.Context, id apid.ID) error

	// PutActorLabels adds or updates actor labels.
	PutActorLabels(ctx context.Context, id apid.ID, labels map[string]string) (Actor, error)

	// DeleteActorLabels removes actor label keys.
	DeleteActorLabels(ctx context.Context, id apid.ID, keys []string) (Actor, error)

	// PutActorAnnotations adds or updates actor annotations.
	PutActorAnnotations(ctx context.Context, id apid.ID, annotations map[string]string) (Actor, error)

	// DeleteActorAnnotations removes actor annotation keys.
	DeleteActorAnnotations(ctx context.Context, id apid.ID, keys []string) (Actor, error)

	// ListActorsBuilder returns a builder for listing actors.
	ListActorsBuilder() ListActorsBuilder

	// ListActorsFromCursor continues listing actors from a cursor.
	ListActorsFromCursor(ctx context.Context, cursor string) (ListActorsExecutor, error)

	/*
	 *
	 * Namespaces
	 *
	 */

	// GetNamespace returns a namespace by path.
	GetNamespace(ctx context.Context, path string) (Namespace, error)

	// CreateNamespace creates a new namespace.
	CreateNamespace(
		ctx context.Context,
		namespace *nschema.Namespace,
	) (Namespace, error)

	// UpdateNamespaceLabels replaces all labels on a namespace.
	UpdateNamespaceLabels(
		ctx context.Context,
		path string,
		labels map[string]string,
	) (Namespace, error)

	// PutNamespaceLabels adds or updates the specified labels on a namespace.
	PutNamespaceLabels(
		ctx context.Context,
		path string,
		labels map[string]string,
	) (Namespace, error)

	// DeleteNamespaceLabels removes the specified label keys from a namespace.
	DeleteNamespaceLabels(
		ctx context.Context,
		path string,
		keys []string,
	) (Namespace, error)

	// UpdateNamespaceAnnotations replaces all annotations on a namespace.
	UpdateNamespaceAnnotations(
		ctx context.Context,
		path string,
		annotations map[string]string,
	) (Namespace, error)

	// PutNamespaceAnnotations adds or updates the specified annotations on a
	// namespace.
	PutNamespaceAnnotations(
		ctx context.Context,
		path string,
		annotations map[string]string,
	) (Namespace, error)

	// DeleteNamespaceAnnotations removes the specified annotation keys from a
	// namespace.
	DeleteNamespaceAnnotations(
		ctx context.Context,
		path string,
		keys []string,
	) (Namespace, error)

	// EnsureNamespaceAncestorPath ensures that the specified namespace path
	// exists in the database.
	EnsureNamespaceAncestorPath(
		ctx context.Context,
		targetNamespace string,
		labels map[string]string,
	) (Namespace, error)

	// SetNamespaceKey sets the key for a namespace.
	SetNamespaceKey(
		ctx context.Context,
		path string,
		ekId apid.ID,
	) (Namespace, error)

	// ClearNamespaceKey clears the key for a namespace (falls back to parent).
	ClearNamespaceKey(
		ctx context.Context,
		path string,
	) (Namespace, error)

	// ListNamespacesBuilder returns a builder to allow the caller to list
	// namespaces matching certain criteria.
	ListNamespacesBuilder() ListNamespacesBuilder

	// ListNamespacesFromCursor continues listing namespaces from a cursor to
	// support pagination.
	ListNamespacesFromCursor(
		ctx context.Context,
		cursor string,
	) (ListNamespacesExecutor, error)

	/*
	 *
	 * Keys
	 *
	 */

	// GetKey returns a key by ID.
	GetKey(ctx context.Context, id apid.ID) (Key, error)

	// CreateKey creates a new managed Key resource.
	CreateKey(
		ctx context.Context,
		resource *keyschema.Key,
	) (Key, error)

	// UpdateKeyName renames a key addressed by immutable ID.
	UpdateKeyName(
		ctx context.Context,
		id apid.ID,
		name scommon.ResourceName,
	) (Key, error)

	// GetKeyData returns the decrypted provider configuration for a key.
	GetKeyData(ctx context.Context, id apid.ID) (*cfgschema.KeyData, error)

	// UpdateKeyData replaces the provider configuration for a key.
	UpdateKeyData(
		ctx context.Context,
		id apid.ID,
		keyData *cfgschema.KeyData,
	) (Key, error)

	// DeleteKey soft deletes a key.
	DeleteKey(ctx context.Context, id apid.ID) error

	// DeleteUnusedKey refuses keys with namespace references or any DEK history.
	DeleteUnusedKey(ctx context.Context, id apid.ID) error

	// SetKeyState sets the state of a key.
	SetKeyState(ctx context.Context, id apid.ID, state database.KeyState) error

	// UpdateKeyLabels replaces all labels on an encryption key.
	UpdateKeyLabels(
		ctx context.Context,
		id apid.ID,
		labels map[string]string,
	) (Key, error)

	// PutKeyLabels adds or updates the specified labels on an encryption key.
	PutKeyLabels(
		ctx context.Context,
		id apid.ID,
		labels map[string]string,
	) (Key, error)

	// DeleteKeyLabels removes the specified label keys from an encryption key.
	DeleteKeyLabels(ctx context.Context, id apid.ID, keys []string) (Key, error)

	// UpdateKeyAnnotations replaces all annotations on an encryption key.
	UpdateKeyAnnotations(
		ctx context.Context,
		id apid.ID,
		annotations map[string]string,
	) (Key, error)

	// PutKeyAnnotations adds or updates the specified annotations on an
	// encryption key.
	PutKeyAnnotations(
		ctx context.Context,
		id apid.ID,
		annotations map[string]string,
	) (Key, error)

	// DeleteKeyAnnotations removes the specified annotation keys from an
	// encryption key.
	DeleteKeyAnnotations(
		ctx context.Context,
		id apid.ID,
		keys []string,
	) (Key, error)

	// ListKeysBuilder returns a builder to allow the caller to list keys
	// matching certain criteria.
	ListKeysBuilder() ListKeysBuilder

	// ListKeysFromCursor continues listing keys from a cursor to support
	// pagination.
	ListKeysFromCursor(
		ctx context.Context,
		cursor string,
	) (ListKeysExecutor, error)

	/*
	 *
	 * Rate Limits
	 *
	 */

	// GetRateLimit returns a rate limit by ID.
	GetRateLimit(ctx context.Context, id apid.ID) (RateLimit, error)

	// CreateRateLimit creates a canonical rate-limit resource.
	CreateRateLimit(
		ctx context.Context,
		resource *rlschema.RateLimit,
	) (RateLimit, error)

	// UpdateRateLimit applies a validated canonical resource update.
	UpdateRateLimit(
		ctx context.Context,
		id apid.ID,
		resource *rlschema.RateLimit,
	) (RateLimit, error)

	// DeleteRateLimit soft deletes a rate limit.
	DeleteRateLimit(ctx context.Context, id apid.ID) error

	// UpdateRateLimitLabels replaces all user labels on a rate limit.
	UpdateRateLimitLabels(
		ctx context.Context,
		id apid.ID,
		labels map[string]string,
	) (RateLimit, error)

	// PutRateLimitLabels merges the supplied labels into the existing set.
	PutRateLimitLabels(
		ctx context.Context,
		id apid.ID,
		labels map[string]string,
	) (RateLimit, error)

	// DeleteRateLimitLabels removes the specified user-label keys.
	DeleteRateLimitLabels(
		ctx context.Context,
		id apid.ID,
		keys []string,
	) (RateLimit, error)

	// UpdateRateLimitAnnotations replaces all annotations on a rate limit.
	UpdateRateLimitAnnotations(
		ctx context.Context,
		id apid.ID,
		annotations map[string]string,
	) (RateLimit, error)

	// PutRateLimitAnnotations merges the supplied annotations into the existing set.
	PutRateLimitAnnotations(
		ctx context.Context,
		id apid.ID,
		annotations map[string]string,
	) (RateLimit, error)

	// DeleteRateLimitAnnotations removes the specified annotation keys.
	DeleteRateLimitAnnotations(
		ctx context.Context,
		id apid.ID,
		keys []string,
	) (RateLimit, error)

	// ListRateLimitsBuilder returns a builder for listing rate limits.
	ListRateLimitsBuilder() ListRateLimitsBuilder

	// ListRateLimitsFromCursor continues listing rate limits from a cursor.
	ListRateLimitsFromCursor(
		ctx context.Context,
		cursor string,
	) (ListRateLimitsExecutor, error)

	// DryRunRateLimit answers "would this request be rate-limited?" against the
	// same in-memory rule cache the enforcer uses. Counters are not incremented
	// — Limiter.Peek inspects state without writing. Returns the per-rule match
	// + would-allow outcome plus the post-hydration namespace and label
	// snapshot.
	DryRunRateLimit(
		ctx context.Context,
		req DryRunRateLimitRequest,
	) (DryRunRateLimitResult, error)

	/*
	 *
	 * Tools
	 *
	 */

	// GetTool returns the management view of a live standalone or generated Tool.
	GetTool(ctx context.Context, id apid.ID) (Tool, error)

	// DescribeTool returns the usage descriptor for a Tool on which the request
	// has an effective invocation grant. Missing and denied Tools both return
	// ErrNotFound. An empty detail selects the full captured schemas.
	DescribeTool(ctx context.Context, ra *authcore.RequestAuth, id apid.ID, detail schemaapi.ToolSchemaDetail) (*schemaapi.ToolDescriptor, error)

	// InvokeTool authorizes and executes one captured Tool revision on its
	// connection. An expected revision pins the invocation to the caller's
	// discovery result. Known execution failures return a ToolResult with send
	// evidence.
	InvokeTool(ctx context.Context, ra *authcore.RequestAuth, id apid.ID, expectedRevision *uint64, arguments scommon.RawJSON) (*schemaapi.ToolResult, error)

	// SearchTools returns one page of permitted usage descriptors. Continuations
	// are scoped to the caller, query, and matching catalog.
	SearchTools(ctx context.Context, ra *authcore.RequestAuth, query schemaapi.ToolSearchQuery) (*schemaapi.ToolDescriptorList, error)

	// ListAgentConnections returns unique minimal connection identities visible
	// through current Tool grants or independent proxy permission. Continuations
	// are bound to the request's effective authorization and visible catalog.
	ListAgentConnections(ctx context.Context, ra *authcore.RequestAuth, query schemaapi.AgentConnectionListQuery) (*schemaapi.AgentConnectionList, error)

	// CreateTool resolves the connection, compiles the definition, and publishes
	// revision 1 of a new standalone Tool. Generated ownership cannot be created.
	CreateTool(ctx context.Context, resource *toolschema.Tool) (Tool, error)

	// UpdateTool compiles a complete replacement and atomically publishes it as
	// the next revision, provided expectedRevision is still active. Generated
	// Tools return ErrToolManaged; stale revisions return ErrToolRevisionConflict.
	UpdateTool(ctx context.Context, id apid.ID, expectedRevision uint64, resource *toolschema.Tool) (Tool, error)

	// DeleteTool soft-deletes a standalone Tool if expectedRevision is still
	// active, retaining its revision history. Generated Tools return ErrToolManaged.
	DeleteTool(ctx context.Context, id apid.ID, expectedRevision uint64) error

	// ListToolsBuilder starts a listing of management Tool resources.
	ListToolsBuilder() ListToolsBuilder

	// ListToolsFromCursor continues a Tool listing with its original filters.
	ListToolsFromCursor(ctx context.Context, cursor string) (ListToolsExecutor, error)

	/*
	 *
	 * ToolSets
	 *
	 */

	// GetToolSet returns a ToolSet's default projection: its primary generation,
	// otherwise its draft, otherwise its newest live generation.
	GetToolSet(ctx context.Context, id apid.ID) (ToolSet, error)

	// GetToolSetGeneration returns one live generation projected with the current
	// logical selector.
	GetToolSetGeneration(ctx context.Context, id apid.ID, generation uint64) (ToolSet, error)

	// CreateToolSet creates the logical ToolSet and its first generation, and
	// publishes that generation when primary is requested.
	CreateToolSet(ctx context.Context, resource *toolsetschema.ToolSet) (ToolSet, error)

	// UpdateToolSet applies a patch through the logical endpoint. Metadata and
	// selector changes never create a generation; definition or release changes
	// edit the draft, cloning the default generation into one when needed.
	UpdateToolSet(ctx context.Context, id apid.ID, patch *toolsetschema.ToolSetPatch) (ToolSet, error)

	// CreateToolSetGeneration creates a new draft cloned from the newest
	// generation, then applies an optional generation patch, which may replace
	// the definition or request publication. An existing draft returns
	// ErrDraftAlreadyExists.
	CreateToolSetGeneration(ctx context.Context, id apid.ID, patch *toolsetschema.ToolSetPatch) (ToolSet, error)

	// UpdateToolSetGeneration patches one explicit draft generation. Selector and
	// logical metadata changes are rejected; published generations return
	// ErrNotDraft.
	UpdateToolSetGeneration(ctx context.Context, id apid.ID, generation uint64, patch *toolsetschema.ToolSetPatch) (ToolSet, error)

	// RefreshToolSetSource acquires an OpenAPI source and attaches an encrypted
	// snapshot to the editable draft, cloning the latest definition if needed.
	// The actor must have update permission and any per-fetch proxy permissions.
	RefreshToolSetSource(ctx context.Context, requestAuth *authcore.RequestAuth, id apid.ID) (ToolSet, error)

	// DeleteToolSet soft-deletes the logical ToolSet, which hides every generation.
	DeleteToolSet(ctx context.Context, id apid.ID) error

	// ListToolSetsBuilder starts a listing of logical ToolSets in their default projection.
	ListToolSetsBuilder() ListToolSetsBuilder

	// ListToolSetsFromCursor continues a ToolSet listing with its original filters.
	ListToolSetsFromCursor(ctx context.Context, cursor string) (ListToolSetsExecutor, error)

	// ListToolSetGenerationsBuilder starts a listing of one ToolSet's generations,
	// oldest first unless OrderBy selects another order.
	ListToolSetGenerationsBuilder() ListToolSetGenerationsBuilder

	// ListToolSetGenerationsFromCursor continues a generation listing.
	ListToolSetGenerationsFromCursor(ctx context.Context, cursor string) (ListToolSetGenerationsExecutor, error)

	// ListConnectionToolSetBindingsBuilder starts a listing of one connection's
	// ToolSet assignments and their installation status.
	ListConnectionToolSetBindingsBuilder() ListConnectionToolSetBindingsBuilder

	// ListConnectionToolSetBindingsFromCursor continues a binding listing.
	ListConnectionToolSetBindingsFromCursor(ctx context.Context, cursor string) (ListConnectionToolSetBindingsExecutor, error)

	// MigrateToolSetBinding captures one installed binding and starts a durable
	// migration to a primary or active generation. A zero timeout selects ten
	// minutes. The service accepts timeouts up to thirty minutes. The returned
	// task tracks execution after admission.
	MigrateToolSetBinding(ctx context.Context, connectionID, toolSetID apid.ID, targetGeneration uint64, timeout time.Duration) (*tasks.TaskInfo, error)

	/*
	 *
	 * Tasks
	 *
	 */

	RegisterTasks(mux *asynq.ServeMux)
	RegisterWorkflows(worker *apworkflows.Worker) error
	GetCronTasks() []*asynq.PeriodicTaskConfig

	// RunResourceChangeRelay delivers changes from the resource change outbox
	// to their subscribers until ctx is done, then returns nil. Only one relay
	// may run at a time across the deployment; the caller is responsible for
	// that, as the worker is with a Redis lock that cancels ctx when lost.
	RunResourceChangeRelay(ctx context.Context) error
}
