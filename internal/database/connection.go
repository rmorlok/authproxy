package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/hashicorp/go-multierror"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	smeta "github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

func init() {
	RegisterEncryptedField(EncryptedFieldRegistration{
		Table:          ConnectionsTable,
		PrimaryKeyCols: []string{"id"},
		EncryptedCols:  []string{"encrypted_configuration"},
		NamespaceCol:   "namespace",
	})
}

type ConnectionState string

const (
	// ConnectionStateSetup is the initial state — a connection in setup
	// has been persisted and has one or more setup steps in progress.
	ConnectionStateSetup ConnectionState = "setup"
	// ConnectionStateConfigured means setup is complete. The connection
	// may or may not be currently usable; whether the credentials still
	// work is the orthogonal ConnectionHealthState axis (e.g. an OAuth2
	// connection with a revoked refresh token stays Configured but flips
	// unhealthy until reauth).
	ConnectionStateConfigured    ConnectionState = "configured"
	ConnectionStateDisabled      ConnectionState = "disabled"
	ConnectionStateDisconnecting ConnectionState = "disconnecting"
	ConnectionStateDisconnected  ConnectionState = "disconnected"
)

func IsValidConnectionState[T string | ConnectionState](state T) bool {
	switch ConnectionState(state) {
	case ConnectionStateSetup,
		ConnectionStateConfigured,
		ConnectionStateDisabled,
		ConnectionStateDisconnecting,
		ConnectionStateDisconnected:
		return true
	default:
		return false
	}
}

// ConnectionHealthState is the operational health signal for a connection,
// distinct from its lifecycle state. A connection can be Configured and
// unhealthy simultaneously — for example, an OAuth2 connection whose refresh
// token has been revoked stays in ConnectionStateConfigured but flips to
// unhealthy until the user re-authenticates. Probe-driven and refresh-driven
// signals both write to this field; UI surfaces it to drive the unified
// reauth action.
type ConnectionHealthState string

const (
	ConnectionHealthStateHealthy   ConnectionHealthState = "healthy"
	ConnectionHealthStateUnhealthy ConnectionHealthState = "unhealthy"
)

func IsValidConnectionHealthState[T string | ConnectionHealthState](state T) bool {
	switch ConnectionHealthState(state) {
	case ConnectionHealthStateHealthy,
		ConnectionHealthStateUnhealthy:
		return true
	default:
		return false
	}
}

const ConnectionsTable = "connections"

type Connection struct {
	Id                     apid.ID
	Namespace              string
	Name                   scommon.ResourceName
	State                  ConnectionState
	HealthState            ConnectionHealthState
	ConnectorId            apid.ID
	ConnectorGeneration    uint64
	Labels                 Labels
	Annotations            Annotations
	EncryptedConfiguration *encfield.EncryptedField
	EncryptedAt            *time.Time
	SetupStep              *cschema.SetupStep
	SetupError             *string
	CreatedAt              time.Time
	UpdatedAt              time.Time
	DeletedAt              *time.Time
}

func (c *Connection) cols() []string {
	return []string{
		"id",
		"namespace",
		"name",
		"state",
		"health_state",
		"connector_id",
		"connector_generation",
		"labels",
		"annotations",
		"encrypted_configuration",
		"encrypted_at",
		"setup_step_id",
		"setup_error",
		"created_at",
		"updated_at",
		"deleted_at",
	}
}

func (c *Connection) fields() []any {
	return []any{
		&c.Id,
		&c.Namespace,
		&c.Name,
		&c.State,
		&c.HealthState,
		&c.ConnectorId,
		&c.ConnectorGeneration,
		&c.Labels,
		&c.Annotations,
		&c.EncryptedConfiguration,
		&c.EncryptedAt,
		&c.SetupStep,
		&c.SetupError,
		&c.CreatedAt,
		&c.UpdatedAt,
		&c.DeletedAt,
	}
}

func (c *Connection) values() []any {
	return []any{
		c.Id,
		c.Namespace,
		c.Name,
		c.State,
		c.healthStateForInsert(),
		c.ConnectorId,
		c.ConnectorGeneration,
		c.Labels,
		c.Annotations,
		c.EncryptedConfiguration,
		c.EncryptedAt,
		c.SetupStep,
		c.SetupError,
		c.CreatedAt,
		c.UpdatedAt,
		c.DeletedAt,
	}
}

func (c *Connection) normalize() {
	if c.Name == "" && !c.Id.IsNil() {
		c.Name = scommon.ResourceName(c.Id.String())
	}
}

// healthStateForInsert defaults the column to healthy when callers construct
// a Connection without explicitly setting HealthState. The DB column has a
// default but squirrel sends an empty string on Insert which would otherwise
// fail validation on reads.
func (c *Connection) healthStateForInsert() ConnectionHealthState {
	if c.HealthState == "" {
		return ConnectionHealthStateHealthy
	}
	return c.HealthState
}

func (c *Connection) GetId() apid.ID {
	return c.Id
}

func (c *Connection) GetConnectorId() apid.ID {
	return c.ConnectorId
}

func (c *Connection) GetConnectorGeneration() uint64 {
	return c.ConnectorGeneration
}

func (c *Connection) GetNamespace() string {
	return c.Namespace
}

func (c *Connection) GetLabels() map[string]string {
	return c.Labels
}

func (c *Connection) GetAnnotations() map[string]string {
	return c.Annotations
}

func (c *Connection) Validate() error {
	result := &multierror.Error{}

	if c.Id == apid.Nil {
		result = multierror.Append(result, errors.New("connection id is required"))
	}

	if err := c.Id.ValidatePrefix(apid.PrefixConnection); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connection id: %w", err))
	}

	if err := c.Name.Validate(); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connection name: %w", err))
	}

	if err := namespace.ValidatePath(c.Namespace); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connection namespace path: %w", err))
	}

	if !IsValidConnectionState(c.State) {
		result = multierror.Append(result, errors.New("invalid connection state"))
	}

	if c.HealthState != "" && !IsValidConnectionHealthState(c.HealthState) {
		result = multierror.Append(result, errors.New("invalid connection health state"))
	}

	if c.ConnectorId == apid.Nil {
		result = multierror.Append(result, errors.New("connection connector id is required"))
	}

	if err := c.ConnectorId.ValidatePrefix(apid.PrefixConnector); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connection connector id: %w", err))
	}

	if c.ConnectorGeneration == 0 {
		result = multierror.Append(result, errors.New("connection connector generation is required"))
	}

	if err := c.Labels.Validate(); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connection labels: %w", err))
	}

	if err := c.Annotations.Validate(); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connection annotations: %w", err))
	}

	return result.ErrorOrNil()
}

func (s *service) CreateConnection(ctx context.Context, c *Connection) error {
	if c == nil {
		return errors.New("connection is required")
	}

	c.normalize()

	if err := c.Validate(); err != nil {
		return err
	}

	return s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		// Fetch parent labels for carry-forward materialization. Missing
		// parents yield nil — the daily consistency checker reconciles any
		// drift if the parent appears later.
		cvLabels, err := s.fetchLabelsForCarryForward(ctx, tx, ConnectorsTable, sq.Eq{
			"id":         c.ConnectorId,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}
		nsLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
			"path":       c.Namespace,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}

		cpy := *c
		// Order: cv first, ns second so the connection's own namespace
		// overrides the cv's namespace pass-through on apxy/ns/-/* keys.
		// Then InjectSelfImplicitLabels writes apxy/cxn/-/* on top.
		cpy.Labels = ApplyParentCarryForward(
			cpy.Labels,
			ParentCarryForward{Rt: ApidPrefixToLabelToken(apid.PrefixConnector), Labels: cvLabels},
			ParentCarryForward{Rt: NamespaceLabelToken, Labels: nsLabels},
		)
		cpy.Labels = InjectSelfImplicitLabels(cpy.Id, cpy.Name, cpy.Namespace, cpy.Labels)

		now := apctx.GetClock(ctx).Now()
		cpy.CreatedAt = now
		cpy.UpdatedAt = now

		result, err := s.sq.
			Insert(ConnectionsTable).
			Columns(cpy.cols()...).
			Values(cpy.values()...).
			RunWith(tx).
			Exec()
		if err != nil {
			return wrapDatabaseMutationError("failed to create connection", err)
		}

		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}

		if affected == 0 {
			return errors.New("failed to create connection; no rows inserted")
		}

		// A new connection is created with its first effective labels, so
		// label-based subscribers see it as a labels change too.
		return changes.recordChange(
			ResourceChangeKindConnection,
			cpy.Id,
			cpy.Namespace,
			ResourceChangeAspectCreated|ResourceChangeAspectLabels,
		)
	})
}

func (s *service) GetConnection(ctx context.Context, id apid.ID) (*Connection, error) {
	var result Connection
	err := s.sq.
		Select(result.cols()...).
		From(ConnectionsTable).
		Where(sq.Eq{"id": id, "deleted_at": nil}).
		RunWith(s.db).
		QueryRow().
		Scan(result.fields()...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}

		return nil, err
	}

	return &result, nil
}

// UpdateConnectionName renames one live connection addressed by immutable ID.
func (s *service) UpdateConnectionName(ctx context.Context, id apid.ID, name scommon.ResourceName) (*Connection, error) {
	if id.IsNil() {
		return nil, errors.New("connection id is required")
	}
	if err := id.ValidatePrefix(apid.PrefixConnection); err != nil {
		return nil, fmt.Errorf("invalid connection id: %w", err)
	}
	if err := name.Validate(); err != nil {
		return nil, fmt.Errorf("invalid connection name: %w", err)
	}

	if err := s.updateResourceNameAndSelfLabels(
		ctx,
		ConnectionsTable,
		id,
		name,
		ResourceChangeKindConnection,
	); err != nil {
		return nil, err
	}
	return s.GetConnection(ctx, id)
}

// lockLiveConnectionForCredentialWrite locks a live parent until tx finishes
// and returns ErrNotFound for a missing or deleted connection. Call it before
// reading or writing credentials. A neutral write acquires SQLite's write lock
// without a snapshot upgrade, and PostgreSQL rechecks the live-row predicate
// after waiting for a concurrent deletion.
func (s *service) lockLiveConnectionForCredentialWrite(ctx context.Context, tx *sql.Tx, id apid.ID) error {
	result, err := s.sq.Update(ConnectionsTable).
		Set("updated_at", sq.Expr("updated_at")).
		Where(sq.Eq{"id": id, "deleted_at": nil}).
		RunWith(tx).
		ExecContext(ctx)
	if err != nil {
		return fmt.Errorf("failed to lock live connection: %w", err)
	}

	matched, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to count locked connections: %w", err)
	}
	if matched == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteConnection soft-deletes a connection, its active credentials, and its
// active OAuth2 tokens in one transaction. It records a Deleted change for a
// live connection. A repeat deletion refreshes the connection's timestamps
// and records no change. It returns ErrNotFound when no connection has id.
func (s *service) DeleteConnection(ctx context.Context, id apid.ID) error {
	return s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		now := apctx.GetClock(ctx).Now()

		update := s.sq.Update(ConnectionsTable).
			Set("updated_at", now).
			Set("deleted_at", now).
			Where(sq.Eq{"id": id})

		// Record a deletion only for a connection that was live.
		deleted, err := changes.updateOneAndRecord(
			update.Where(sq.Eq{"deleted_at": nil}),
			resourceChangeTarget{
				Kind:       ResourceChangeKindConnection,
				ResourceId: id,
				Aspects:    ResourceChangeAspectDeleted,
			},
		)
		if err != nil {
			return fmt.Errorf("failed to soft delete connection: %w", err)
		}

		if !deleted {
			// Refresh an existing tombstone and report a missing connection.
			dbResult, err := update.RunWith(tx).ExecContext(ctx)
			if err != nil {
				return fmt.Errorf("failed to soft delete connection: %w", err)
			}

			affected, err := dbResult.RowsAffected()
			if err != nil {
				return fmt.Errorf("failed to soft delete connection: %w", err)
			}
			if affected == 0 {
				return ErrNotFound
			}
			if affected > 1 {
				return errors.New("multiple connections were soft deleted")
			}
		}

		// Waiting credential rotations and token refreshes recheck the parent
		// after this transaction commits, so neither can leave a live row behind.
		if _, err := s.softDeleteActiveConnectionCredentials(ctx, tx, id, now); err != nil {
			return err
		}
		_, err = s.softDeleteActiveOAuth2Tokens(ctx, tx, id, now)
		return err
	})
}

// SetConnectionState sets a live connection's lifecycle state and records a
// state change only when the state actually changed. Setting the current state
// again still refreshes updated_at, as before, but records nothing. It returns
// ErrNotFound when no live connection has id.
func (s *service) SetConnectionState(
	ctx context.Context,
	id apid.ID,
	state ConnectionState,
) error {
	if id == apid.Nil {
		return errors.New("connection id is required")
	}

	if !IsValidConnectionState(state) {
		return errors.New("invalid connection state")
	}

	return s.setStateAndRecord(
		ctx,
		ConnectionsTable,
		sq.Eq{"id": id, "deleted_at": nil},
		"state",
		state,
		resourceChangeTarget{Kind: ResourceChangeKindConnection, ResourceId: id},
	)
}

// SetConnectionHealthState sets a live connection's health state and records a
// state change only when the health state actually changed. It returns
// ErrNotFound when no live connection has id.
func (s *service) SetConnectionHealthState(ctx context.Context, id apid.ID, state ConnectionHealthState) error {
	if id == apid.Nil {
		return errors.New("connection id is required")
	}

	if !IsValidConnectionHealthState(state) {
		return errors.New("invalid connection health state")
	}

	return s.setStateAndRecord(
		ctx,
		ConnectionsTable,
		sq.Eq{"id": id, "deleted_at": nil},
		"health_state",
		state,
		resourceChangeTarget{Kind: ResourceChangeKindConnection, ResourceId: id},
	)
}

// SetConnectionSetupStep sets a live connection's setup step and records a state change
// when the value changed. Setting the current value, including clearing an
// already empty step, refreshes updated_at but records nothing, so repeating a
// step doesn't wake subscribers. It returns ErrNotFound when no live connection
// has id.
func (s *service) SetConnectionSetupStep(ctx context.Context, id apid.ID, setupStep *cschema.SetupStep) error {
	if id == apid.Nil {
		return errors.New("connection id is required")
	}

	err := s.setStateAndRecord(
		ctx,
		ConnectionsTable,
		sq.Eq{"id": id, "deleted_at": nil},
		"setup_step_id",
		setupStep,
		resourceChangeTarget{Kind: ResourceChangeKindConnection, ResourceId: id},
	)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("failed to update connection setup step: %w", err)
	}
	return err
}

// SetConnectionSetupError sets a live connection's setup error and records a state change
// when the value changed. Setting the current value, including clearing an
// already empty error, refreshes updated_at but records nothing, so no-op
// writes such as a reauthorization clearing a missing error don't wake
// subscribers. It returns ErrNotFound when no live connection has id.
func (s *service) SetConnectionSetupError(ctx context.Context, id apid.ID, setupError *string) error {
	if id == apid.Nil {
		return errors.New("connection id is required")
	}

	err := s.setStateAndRecord(
		ctx,
		ConnectionsTable,
		sq.Eq{"id": id, "deleted_at": nil},
		"setup_error",
		setupError,
		resourceChangeTarget{Kind: ResourceChangeKindConnection, ResourceId: id},
	)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("failed to update connection setup error: %w", err)
	}
	return err
}

// SetConnectionEncryptedConfiguration sets a live connection's configuration and records a spec change.
// It returns ErrNotFound when no live connection has id.
func (s *service) SetConnectionEncryptedConfiguration(ctx context.Context, id apid.ID, encryptedConfig *encfield.EncryptedField) error {
	if id == apid.Nil {
		return errors.New("connection id is required")
	}

	now := apctx.GetClock(ctx).Now()
	err := s.updateLiveRowAndRecord(
		ctx,
		s.sq.Update(ConnectionsTable).
			Set("updated_at", now).
			Set("encrypted_configuration", encryptedConfig).
			Set("encrypted_at", &now).
			Where(sq.Eq{"id": id, "deleted_at": nil}),
		resourceChangeTarget{
			Kind:       ResourceChangeKindConnection,
			ResourceId: id,
			Aspects:    ResourceChangeAspectSpec,
		},
	)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("failed to update connection configuration: %w", err)
	}
	return err
}

// ConnectionGenerationMigrationUpdate is the complete connection row replacement
// produced by a connector-generation migration. The database layer applies it in a
// single transaction so the target generation, encrypted configuration, labels,
// annotations, setup state, and health state cannot be partially persisted.
type ConnectionGenerationMigrationUpdate struct {
	Id                     apid.ID
	ConnectorId            apid.ID
	ConnectorGeneration    uint64
	EncryptedConfiguration *encfield.EncryptedField
	UserLabels             map[string]string
	Annotations            map[string]string
	SetupStep              *cschema.SetupStep
	SetupError             *string
	HealthState            *ConnectionHealthState
}

func (u ConnectionGenerationMigrationUpdate) validate() error {
	result := &multierror.Error{}
	if u.Id == apid.Nil {
		result = multierror.Append(result, errors.New("connection id is required"))
	}
	if err := u.Id.ValidatePrefix(apid.PrefixConnection); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connection id: %w", err))
	}
	if u.ConnectorId == apid.Nil {
		result = multierror.Append(result, errors.New("connector id is required"))
	}
	if err := u.ConnectorId.ValidatePrefix(apid.PrefixConnector); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connector id: %w", err))
	}
	if u.ConnectorGeneration == 0 {
		result = multierror.Append(result, errors.New("connector generation is required"))
	}
	if err := smeta.ValidateUserLabels(u.UserLabels); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid migration labels: %w", err))
	}
	if err := smeta.ValidateAnnotations(u.Annotations); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid migration annotations: %w", err))
	}
	if u.HealthState != nil && !IsValidConnectionHealthState(*u.HealthState) {
		result = multierror.Append(result, errors.New("invalid connection health state"))
	}
	return result.ErrorOrNil()
}

func (s *service) UpdateConnectionForGenerationMigration(ctx context.Context, update ConnectionGenerationMigrationUpdate) (*Connection, error) {
	if err := update.validate(); err != nil {
		return nil, err
	}

	var result *Connection
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		// Lock the row so the labels compared below for the outbox are the
		// ones this update replaces.
		var existing Connection
		err := s.sq.
			Select(existing.cols()...).
			From(ConnectionsTable).
			Where(sq.Eq{"id": update.Id, "deleted_at": nil}).
			Suffix(s.rowWriteLock()).
			RunWith(tx).
			QueryRow().
			Scan(existing.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		cvLabels, err := s.fetchLabelsForCarryForward(ctx, tx, ConnectorsTable, sq.Eq{
			"id":         update.ConnectorId,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}
		nsLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
			"path":       existing.Namespace,
			"deleted_at": nil,
		})
		if err != nil {
			return err
		}

		newLabels := ApplyParentCarryForward(
			Labels(update.UserLabels),
			ParentCarryForward{Rt: ApidPrefixToLabelToken(apid.PrefixConnector), Labels: cvLabels},
			ParentCarryForward{Rt: NamespaceLabelToken, Labels: nsLabels},
		)
		newLabels = InjectSelfImplicitLabels(update.Id, existing.Name, existing.Namespace, newLabels)

		now := apctx.GetClock(ctx).Now()
		healthState := existing.HealthState
		if update.HealthState != nil {
			healthState = *update.HealthState
		}

		dbResult, err := s.sq.
			Update(ConnectionsTable).
			Set("connector_id", update.ConnectorId).
			Set("connector_generation", update.ConnectorGeneration).
			Set("labels", newLabels).
			Set("annotations", Annotations(update.Annotations)).
			Set("encrypted_configuration", update.EncryptedConfiguration).
			Set("encrypted_at", &now).
			Set("setup_step_id", update.SetupStep).
			Set("setup_error", update.SetupError).
			Set("health_state", healthState).
			Set("updated_at", now).
			Where(sq.Eq{"id": update.Id, "deleted_at": nil}).
			RunWith(tx).
			Exec()
		if err != nil {
			return err
		}
		affected, err := dbResult.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return ErrNotFound
		}
		if affected > 1 {
			return fmt.Errorf("multiple connections updated during migration: %w", ErrViolation)
		}

		// The migration rewrites the connection's generation, configuration,
		// setup progress and health, so it records spec and state. Migration
		// hooks and the new generation's labels can also change its effective
		// labels and annotations; those are recorded only when they did.
		aspects := ResourceChangeAspectSpec | ResourceChangeAspectState
		if !labelsEqual(existing.Labels, newLabels) {
			aspects |= ResourceChangeAspectLabels
		}
		if !maps.Equal(existing.Annotations, Annotations(update.Annotations)) {
			aspects |= ResourceChangeAspectAnnotations
		}
		if err := changes.recordChange(
			ResourceChangeKindConnection,
			existing.Id,
			existing.Namespace,
			aspects,
		); err != nil {
			return err
		}

		existing.ConnectorId = update.ConnectorId
		existing.ConnectorGeneration = update.ConnectorGeneration
		existing.Labels = newLabels
		existing.Annotations = Annotations(update.Annotations)
		existing.EncryptedConfiguration = update.EncryptedConfiguration
		existing.EncryptedAt = &now
		existing.SetupStep = update.SetupStep
		existing.SetupError = update.SetupError
		existing.HealthState = healthState
		existing.UpdatedAt = now
		result = &existing
		return nil
	})
	return result, err
}

type ConnectionOrderByField string

const (
	ConnectionOrderById        ConnectionOrderByField = "id"
	ConnectionOrderByNamespace ConnectionOrderByField = "namespace"
	ConnectionOrderByState     ConnectionOrderByField = "state"
	ConnectionOrderByCreatedAt ConnectionOrderByField = "created_at"
	ConnectionOrderByUpdatedAt ConnectionOrderByField = "updated_at"
)

func IsValidConnectionOrderByField[T string | ConnectionOrderByField](field T) bool {
	switch ConnectionOrderByField(field) {
	case ConnectionOrderById,
		ConnectionOrderByNamespace,
		ConnectionOrderByState,
		ConnectionOrderByCreatedAt,
		ConnectionOrderByUpdatedAt:
		return true
	default:
		return false
	}
}

type ListConnectionsExecutor interface {
	FetchPage(context.Context) pagination.PageResult[Connection]
	Enumerate(context.Context, pagination.EnumerateCallback[Connection]) error
}

type ListConnectionsBuilder interface {
	ListConnectionsExecutor
	Limit(int32) ListConnectionsBuilder
	// ResumeAfter pages in key order, continuing after a position taken from
	// PageResult.Position; an empty position starts at the beginning. It cannot be
	// combined with OrderBy.
	ResumeAfter(position string) ListConnectionsBuilder
	ForState(ConnectionState) ListConnectionsBuilder
	ForStates([]ConnectionState) ListConnectionsBuilder
	ForConnectorId(id apid.ID) ListConnectionsBuilder
	ForNamespaceMatcher(matcher string) ListConnectionsBuilder
	ForNamespaceMatchers(matchers []string) ListConnectionsBuilder
	ForName(name scommon.ResourceName) ListConnectionsBuilder
	OrderBy(ConnectionOrderByField, pagination.OrderBy) ListConnectionsBuilder
	IncludeDeleted() ListConnectionsBuilder
	WithDeletedHandling(DeletedHandling) ListConnectionsBuilder
	ForLabelSelector(selector string) ListConnectionsBuilder
	WithSetupStepNotNull() ListConnectionsBuilder
	UpdatedBefore(t time.Time) ListConnectionsBuilder
}

type listConnectionsFilters struct {
	s                   *service              `json:"-"`
	StatesVal           []ConnectionState     `json:"states,omitempty"`
	ConnectorIdsVal     []apid.ID             `json:"connectorIds,omitempty"`
	NamespaceMatchers   []string              `json:"namespaceMatchers,omitempty"`
	NameVal             *scommon.ResourceName `json:"name,omitempty"`
	IncludeDeletedVal   bool                  `json:"includeDeleted,omitempty"`
	LabelSelectorVal    *string               `json:"labelSelector,omitempty"`
	SetupStepNotNullVal bool                  `json:"setupStepNotNull,omitempty"`
	UpdatedBeforeVal    *time.Time            `json:"updatedBefore,omitempty"`
	Errors              *multierror.Error     `json:"-"`

	// listPaging owns the page size, order and position. See listPaging.
	listPaging[ConnectionOrderByField]
}

func (l *listConnectionsFilters) addError(e error) ListConnectionsBuilder {
	l.Errors = multierror.Append(l.Errors, e)
	return l
}

func (l *listConnectionsFilters) Limit(limit int32) ListConnectionsBuilder {
	l.listPaging.setLimit(limit)
	return l
}

// ResumeAfter selects key order, continuing after position.
func (l *listConnectionsFilters) ResumeAfter(position string) ListConnectionsBuilder {
	l.listPaging.resumeAfter(position)
	return l
}

func (l *listConnectionsFilters) ForState(state ConnectionState) ListConnectionsBuilder {
	return l.ForStates([]ConnectionState{state})
}

func (l *listConnectionsFilters) ForConnectorId(id apid.ID) ListConnectionsBuilder {
	l.ConnectorIdsVal = []apid.ID{id}
	return l
}

func (l *listConnectionsFilters) ForNamespaceMatcher(matcher string) ListConnectionsBuilder {
	if err := namespace.ValidateMatcher(matcher); err != nil {
		return l.addError(err)
	} else {
		l.NamespaceMatchers = []string{matcher}
	}

	return l
}

func (l *listConnectionsFilters) ForNamespaceMatchers(matchers []string) ListConnectionsBuilder {
	for _, matcher := range matchers {
		if err := namespace.ValidateMatcher(matcher); err != nil {
			return l.addError(err)
		}
	}
	l.NamespaceMatchers = matchers
	return l
}

func (l *listConnectionsFilters) ForName(name scommon.ResourceName) ListConnectionsBuilder {
	if err := name.Validate(); err != nil {
		return l.addError(err)
	}
	l.NameVal = &name
	return l
}

func (l *listConnectionsFilters) ForStates(states []ConnectionState) ListConnectionsBuilder {
	l.StatesVal = states
	return l
}

func (l *listConnectionsFilters) OrderBy(field ConnectionOrderByField, by pagination.OrderBy) ListConnectionsBuilder {
	if IsValidConnectionOrderByField(field) {
		l.listPaging.setOrder(field, by)
	} else {
		return l.addError(fmt.Errorf("invalid order by field: %v", field))
	}
	return l
}

func (l *listConnectionsFilters) IncludeDeleted() ListConnectionsBuilder {
	l.IncludeDeletedVal = true
	return l
}

func (l *listConnectionsFilters) WithDeletedHandling(h DeletedHandling) ListConnectionsBuilder {
	if h == DeletedHandlingExclude {
		l.IncludeDeletedVal = false
	} else {
		l.IncludeDeletedVal = true
	}
	return l
}

func (l *listConnectionsFilters) ForLabelSelector(selector string) ListConnectionsBuilder {
	l.LabelSelectorVal = &selector
	return l
}

func (l *listConnectionsFilters) WithSetupStepNotNull() ListConnectionsBuilder {
	l.SetupStepNotNullVal = true
	return l
}

func (l *listConnectionsFilters) UpdatedBefore(t time.Time) ListConnectionsBuilder {
	l.UpdatedBeforeVal = &t
	return l
}

func (l *listConnectionsFilters) FromCursor(ctx context.Context, cursor string) (ListConnectionsExecutor, error) {
	s := l.s
	parsed, err := pagination.ParseCursor[listConnectionsFilters](ctx, s.cursorEncryptor, cursor)

	if err != nil {
		return nil, err
	}

	*l = *parsed
	l.s = s

	return l, nil
}

func (l *listConnectionsFilters) applyRestrictions(ctx context.Context) sq.SelectBuilder {
	q := l.s.sq.
		Select(util.ToPtr(Connection{}).cols()...).
		From(ConnectionsTable)

	if l.LabelSelectorVal != nil {
		selector, err := ParseLabelSelector(*l.LabelSelectorVal)
		if err != nil {
			l.addError(err)
		} else {
			q = selector.ApplyToSqlBuilderWithProvider(q, "labels", l.s.cfg.GetProvider())
		}
	}

	if !l.IncludeDeletedVal {
		q = q.Where(sq.Eq{"deleted_at": nil})
	}

	if len(l.StatesVal) > 0 {
		q = q.Where(sq.Eq{"state": l.StatesVal})
	}

	if len(l.ConnectorIdsVal) > 0 {
		q = q.Where(sq.Eq{"connector_id": l.ConnectorIdsVal})
	}

	if len(l.NamespaceMatchers) > 0 {
		q = restrictToNamespaceMatchers(q, "namespace", l.NamespaceMatchers)
	}

	if l.NameVal != nil {
		q = q.Where(sq.Eq{"name": *l.NameVal})
	}

	if l.SetupStepNotNullVal {
		q = q.Where(sq.NotEq{"setup_step_id": nil})
	}

	if l.UpdatedBeforeVal != nil {
		q = q.Where(sq.Lt{"updated_at": *l.UpdatedBeforeVal})
	}

	// A stable default is required for cursor pagination. In particular, do
	// not rely on the physical scan order, which can change when indexes are
	// added or the query planner changes its plan.
	q = l.listPaging.apply(q, "id")

	return q
}

func (l *listConnectionsFilters) fetchPage(ctx context.Context) pagination.PageResult[Connection] {
	var err error

	if err = l.Errors.ErrorOrNil(); err != nil {
		return pagination.PageResult[Connection]{Error: err}
	}

	if err = l.listPaging.validate(); err != nil {
		return pagination.PageResult[Connection]{Error: err}
	}

	rows, err := l.applyRestrictions(ctx).
		RunWith(l.s.db).
		Query()
	if err != nil {
		return pagination.PageResult[Connection]{Error: err}
	}
	defer rows.Close()

	var results []Connection
	for rows.Next() {
		var r Connection
		err := rows.Scan(r.fields()...)
		if err != nil {
			return pagination.PageResult[Connection]{Error: err}
		}
		results = append(results, r)
	}

	page, hasMore, position := nextPage(&l.listPaging, results, func(c Connection) string { return string(c.Id) })

	cursor := ""
	if hasMore {
		cursor, err = pagination.MakeCursor(ctx, l.s.cursorEncryptor, l)
		if err != nil {
			return pagination.PageResult[Connection]{Error: err}
		}
	}

	return pagination.PageResult[Connection]{
		HasMore:  hasMore,
		Results:  page,
		Cursor:   cursor,
		Position: position,
	}
}

func (l *listConnectionsFilters) FetchPage(ctx context.Context) pagination.PageResult[Connection] {
	return l.fetchPage(ctx)
}

func (l *listConnectionsFilters) Enumerate(ctx context.Context, callback pagination.EnumerateCallback[Connection]) error {
	// Key order keeps writes made during the walk from moving its position.
	l.listPaging.startEnumerate()

	var err error
	keepGoing := pagination.Continue
	hasMore := true

	for err == nil && hasMore && bool(keepGoing) {
		result := l.FetchPage(ctx)
		hasMore = result.HasMore

		if result.Error != nil {
			return result.Error
		}
		keepGoing, err = callback(result)
	}

	return err
}

// UpdateConnectionLabels replaces all labels on a connection within a single transaction.
// Unlike PutConnectionLabels, this does a full replacement rather than a merge.
func (s *service) UpdateConnectionLabels(ctx context.Context, id apid.ID, labels map[string]string) (*Connection, error) {
	if id == apid.Nil {
		return nil, errors.New("connection id is required")
	}

	if labels != nil {
		if err := smeta.ValidateUserLabels(labels); err != nil {
			return nil, fmt.Errorf("invalid labels: %w", err)
		}
	}

	var result *Connection

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		// Get the current connection within the transaction
		var conn Connection
		err := s.sq.
			Select(conn.cols()...).
			From(ConnectionsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.rowWriteLock()).
			RunWith(tx).
			QueryRow().
			Scan(conn.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		merged, now, err := s.replaceUserLabelsInTableTx(
			ctx,
			tx,
			ConnectionsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			conn.Labels,
			Labels(labels),
		)
		if err != nil {
			return err
		}

		// conn.Labels still holds the labels read before this write.
		if err := changes.recordLabelsChange(
			ResourceChangeKindConnection,
			conn.Id,
			conn.Namespace,
			conn.Labels,
			merged,
		); err != nil {
			return err
		}

		conn.Labels = merged
		conn.UpdatedAt = now
		result = &conn
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// PutConnectionLabels adds or updates the specified labels on a connection within a single transaction.
// Existing labels not in the provided map are preserved.
func (s *service) PutConnectionLabels(ctx context.Context, id apid.ID, labels map[string]string) (*Connection, error) {
	if id == apid.Nil {
		return nil, errors.New("connection id is required")
	}

	if len(labels) == 0 {
		return s.GetConnection(ctx, id)
	}

	if err := smeta.ValidateUserLabels(labels); err != nil {
		return nil, fmt.Errorf("invalid labels: %w", err)
	}

	var result *Connection

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		// Get the current connection within the transaction
		var conn Connection
		err := s.sq.
			Select(conn.cols()...).
			From(ConnectionsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.rowWriteLock()).
			RunWith(tx).
			QueryRow().
			Scan(conn.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		mergedLabels, now, err := s.putLabelsInTableTx(
			ctx,
			tx,
			ConnectionsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			conn.Labels,
			labels,
		)
		if err != nil {
			return err
		}

		// conn.Labels still holds the labels read before this write.
		if err := changes.recordLabelsChange(
			ResourceChangeKindConnection,
			conn.Id,
			conn.Namespace,
			conn.Labels,
			mergedLabels,
		); err != nil {
			return err
		}

		conn.Labels = mergedLabels
		conn.UpdatedAt = now
		result = &conn
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// UpdateConnectionAnnotations replaces all annotations on a connection within a single transaction.
func (s *service) UpdateConnectionAnnotations(
	ctx context.Context,
	id apid.ID,
	annotations map[string]string,
) (*Connection, error) {
	if id == apid.Nil {
		return nil, errors.New("connection id is required")
	}

	if annotations != nil {
		if err := smeta.ValidateAnnotations(annotations); err != nil {
			return nil, fmt.Errorf("invalid annotations: %w", err)
		}
	}

	var result *Connection

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var conn Connection
		err := s.sq.
			Select(conn.cols()...).
			From(ConnectionsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.rowWriteLock()).
			RunWith(tx).
			QueryRow().
			Scan(conn.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		now, err := s.updateAnnotationsInTableTx(
			ctx,
			tx,
			ConnectionsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			Annotations(annotations),
		)
		if err != nil {
			return err
		}

		if err := changes.recordAnnotationsChange(
			ResourceChangeKindConnection,
			id,
			conn.Namespace,
			conn.Annotations,
			annotations,
		); err != nil {
			return err
		}

		conn.Annotations = annotations
		conn.UpdatedAt = now
		result = &conn
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// PutConnectionAnnotations adds or updates the specified annotations on a connection within a single transaction.
func (s *service) PutConnectionAnnotations(
	ctx context.Context,
	id apid.ID,
	annotations map[string]string,
) (*Connection, error) {
	if id == apid.Nil {
		return nil, errors.New("connection id is required")
	}

	if len(annotations) == 0 {
		return s.GetConnection(ctx, id)
	}

	if err := smeta.ValidateAnnotations(annotations); err != nil {
		return nil, fmt.Errorf("invalid annotations: %w", err)
	}

	var result *Connection

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var conn Connection
		err := s.sq.
			Select(conn.cols()...).
			From(ConnectionsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.rowWriteLock()).
			RunWith(tx).
			QueryRow().
			Scan(conn.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		mergedAnnotations, now, err := s.putAnnotationsInTableTx(
			ctx,
			tx,
			ConnectionsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			annotations,
		)
		if err != nil {
			return err
		}

		if err := changes.recordAnnotationsChange(
			ResourceChangeKindConnection,
			id,
			conn.Namespace,
			conn.Annotations,
			mergedAnnotations,
		); err != nil {
			return err
		}

		conn.Annotations = mergedAnnotations
		conn.UpdatedAt = now
		result = &conn
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// DeleteConnectionAnnotations removes the specified annotation keys from a
// connection within a single transaction.
func (s *service) DeleteConnectionAnnotations(
	ctx context.Context,
	id apid.ID,
	keys []string,
) (*Connection, error) {
	if id == apid.Nil {
		return nil, errors.New("connection id is required")
	}

	if len(keys) == 0 {
		return s.GetConnection(ctx, id)
	}

	var result *Connection

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var conn Connection
		err := s.sq.
			Select(conn.cols()...).
			From(ConnectionsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.rowWriteLock()).
			RunWith(tx).
			QueryRow().
			Scan(conn.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		remainingAnnotations, now, err := s.deleteAnnotationsInTableTx(
			ctx,
			tx,
			ConnectionsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			keys,
		)
		if err != nil {
			return err
		}

		if err := changes.recordAnnotationsChange(
			ResourceChangeKindConnection,
			id,
			conn.Namespace,
			conn.Annotations,
			remainingAnnotations,
		); err != nil {
			return err
		}

		conn.Annotations = remainingAnnotations
		conn.UpdatedAt = now
		result = &conn
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

// DeleteConnectionLabels removes the specified label keys from a connection within a single transaction.
// Keys that don't exist are ignored.
func (s *service) DeleteConnectionLabels(
	ctx context.Context,
	id apid.ID,
	keys []string,
) (*Connection, error) {
	if id == apid.Nil {
		return nil, errors.New("connection id is required")
	}

	if len(keys) == 0 {
		return s.GetConnection(ctx, id)
	}

	if err := smeta.ValidateUserLabelDeletionKeys(keys); err != nil {
		return nil, fmt.Errorf("invalid label keys: %w", err)
	}

	var result *Connection

	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		// Get the current connection within the transaction
		var conn Connection
		err := s.sq.
			Select(conn.cols()...).
			From(ConnectionsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.rowWriteLock()).
			RunWith(tx).
			QueryRow().
			Scan(conn.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		remainingLabels, now, err := s.deleteLabelsInTableTx(
			ctx,
			tx,
			ConnectionsTable,
			sq.Eq{
				"id":         id,
				"deleted_at": nil,
			},
			conn.Labels,
			keys,
		)
		if err != nil {
			return err
		}

		// conn.Labels still holds the labels read before this write.
		if err := changes.recordLabelsChange(
			ResourceChangeKindConnection,
			conn.Id,
			conn.Namespace,
			conn.Labels,
			remainingLabels,
		); err != nil {
			return err
		}

		conn.Labels = remainingLabels
		conn.UpdatedAt = now
		result = &conn
		return nil
	})

	if err != nil {
		return nil, err
	}

	return result, nil
}

func (s *service) ListConnectionsBuilder() ListConnectionsBuilder {
	return &listConnectionsFilters{
		s: s,
	}
}

func (s *service) ListConnectionsFromCursor(
	ctx context.Context,
	cursor string,
) (ListConnectionsExecutor, error) {
	b := &listConnectionsFilters{
		s: s,
	}

	return b.FromCursor(ctx, cursor)
}
