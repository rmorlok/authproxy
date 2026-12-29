package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	smeta "github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
)

const ConnectorsTable = "connectors"

// ConnectorState describes availability across all live generations. A primary
// makes the connector active, otherwise a draft takes precedence over archived.
// Destruction takes precedence over every generation's release state.
type ConnectorState string

const (
	ConnectorStateDraft      ConnectorState = "draft"
	ConnectorStateActive     ConnectorState = "active"
	ConnectorStateArchived   ConnectorState = "archived"
	ConnectorStateDestroying ConnectorState = "destroying"
	ConnectorStateDestroyed  ConnectorState = "destroyed"
)

// IsValidConnectorState reports whether state is a logical connector lifecycle state.
func IsValidConnectorState[T string | ConnectorState](state T) bool {
	switch ConnectorState(state) {
	case ConnectorStateDraft,
		ConnectorStateActive,
		ConnectorStateArchived,
		ConnectorStateDestroying,
		ConnectorStateDestroyed:
		return true
	default:
		return false
	}
}

// Connector is the database representation of a logical connector. Definition
// generations are stored separately in connector_generations.
type Connector struct {
	Id          apid.ID
	Namespace   string
	Name        scommon.ResourceName
	Labels      Labels
	Annotations Annotations
	CreatedAt   time.Time
	UpdatedAt   time.Time
	DeletedAt   *time.Time
	State       ConnectorState
}

// cols lists logical connector columns in the order shared by fields and values.
func (c *Connector) cols() []string {
	return []string{
		"id",
		"namespace",
		"name",
		"labels",
		"annotations",
		"created_at",
		"updated_at",
		"deleted_at",
		"state",
	}
}

// fields returns scan destinations for the columns selected by cols.
func (c *Connector) fields() []any {
	return []any{
		&c.Id,
		&c.Namespace,
		&c.Name,
		&c.Labels,
		&c.Annotations,
		&c.CreatedAt,
		&c.UpdatedAt,
		&c.DeletedAt,
		&c.State,
	}
}

// values returns the insert values for the columns listed by cols.
func (c *Connector) values() []any {
	return []any{
		c.Id,
		c.Namespace,
		c.Name,
		c.Labels,
		c.Annotations,
		c.CreatedAt,
		c.UpdatedAt,
		c.DeletedAt,
		c.State,
	}
}

// Validate checks identity, metadata and lifecycle before a connector is stored.
func (c *Connector) Validate() error {
	if c.Id.IsNil() {
		return errors.New("connector id is required")
	}
	if err := c.Id.ValidatePrefix(apid.PrefixConnector); err != nil {
		return fmt.Errorf("invalid connector id: %w", err)
	}
	if err := namespace.ValidatePath(c.Namespace); err != nil {
		return fmt.Errorf("invalid connector namespace: %w", err)
	}
	if !IsValidConnectorState(c.State) {
		return errors.New("invalid connector state")
	}
	if err := c.Name.Validate(); err != nil {
		return fmt.Errorf("invalid connector name: %w", err)
	}
	if err := c.Labels.Validate(); err != nil {
		return fmt.Errorf("invalid connector labels: %w", err)
	}
	if err := c.Annotations.Validate(); err != nil {
		return fmt.Errorf("invalid connector annotations: %w", err)
	}
	return nil
}

// ensureConnectorForDefinition creates the logical connector row for cv, or
// updates an existing one's labels and annotations from cv, inside tx. It fills
// cv's logical fields (state, name, labels, annotations and timestamps) from the stored
// row. It returns the aspects of the connector change the caller must record:
// created and labels for a new connector, or spec for an existing one, since a
// new definition is being written, plus state, labels and annotations when the
// update changed them. The caller records the change once it knows the rest of the
// write, such as whether a generation was promoted. Connections carry the
// connector's labels forward, so a labels change is how they learn of it.
func (s *service) ensureConnectorForDefinition(
	ctx context.Context,
	tx *sql.Tx,
	cv *ConnectorWithDefinition,
) (ResourceChangeAspects, error) {
	sqb := s.sq.RunWith(tx)
	var existing Connector
	err := sqb.
		Select(existing.cols()...).
		From(ConnectorsTable).
		Where(sq.Eq{"id": cv.Id, "deleted_at": nil}).
		// Lock the row so a concurrent label write can't change it between this
		// read and the comparison that decides whether to record.
		Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
		QueryRowContext(ctx).
		Scan(existing.fields()...)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}

	// Upserts only write drafts or primaries and cannot retire a primary.
	// Fold the incoming generation into the locked connector's lifecycle in
	// the same write that stores its metadata.
	next := ConnectorStateDraft
	if cv.GenerationState == ConnectorGenerationStatePrimary {
		next = ConnectorStateActive
	}
	if err == nil {
		if existing.Namespace != cv.Namespace {
			return 0, errors.New("cannot modify connector namespace through a connector generation")
		}
		if cv.Name != "" && cv.Name != existing.Name {
			return 0, errors.New("cannot modify connector name through a connector generation")
		}
		switch existing.State {
		case ConnectorStateActive, ConnectorStateDestroying, ConnectorStateDestroyed:
			next = existing.State
		}

		labels := existing.Labels
		if cv.Labels != nil {
			labels = MergeUpsertLabels(cv.Labels, existing.Labels)
			labels = InjectSelfImplicitLabels(existing.Id, existing.Name, existing.Namespace, labels)
		}
		annotations := existing.Annotations
		if cv.Annotations != nil {
			annotations = cv.Annotations
		}
		now := apctx.GetClock(ctx).Now()
		_, err = sqb.
			Update(ConnectorsTable).
			Set("state", next).
			Set("labels", labels).
			Set("annotations", annotations).
			Set("updated_at", now).
			Where(sq.Eq{"id": existing.Id, "deleted_at": nil}).
			ExecContext(ctx)
		if err != nil {
			return 0, err
		}
		aspects := ResourceChangeAspectSpec
		if existing.State != next {
			aspects |= ResourceChangeAspectState
		}
		if !labelsEqual(existing.Labels, labels) {
			aspects |= ResourceChangeAspectLabels
		}
		if !maps.Equal(existing.Annotations, annotations) {
			aspects |= ResourceChangeAspectAnnotations
		}
		cv.Name = existing.Name
		cv.State = next
		cv.Labels = labels
		cv.Annotations = annotations
		cv.CreatedAt = existing.CreatedAt
		cv.UpdatedAt = now
		cv.DeletedAt = existing.DeletedAt
		return aspects, nil
	}

	name := cv.Name
	if name == "" {
		name = scommon.ResourceName(cv.Id.String())
	}
	nsLabels, err := s.fetchLabelsForCarryForward(ctx, tx, NamespacesTable, sq.Eq{
		"path":       cv.Namespace,
		"deleted_at": nil,
	})
	if err != nil {
		return 0, err
	}
	labels := ApplyParentCarryForward(
		cv.Labels,
		ParentCarryForward{Rt: NamespaceLabelToken, Labels: nsLabels},
	)
	labels = InjectSelfImplicitLabels(cv.Id, name, cv.Namespace, labels)

	now := apctx.GetClock(ctx).Now()
	connector := Connector{
		Id:          cv.Id,
		State:       next,
		Namespace:   cv.Namespace,
		Name:        name,
		Labels:      labels,
		Annotations: cv.Annotations,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := connector.Validate(); err != nil {
		return 0, err
	}

	_, err = sqb.
		Insert(ConnectorsTable).
		Columns(connector.cols()...).
		Values(connector.values()...).
		ExecContext(ctx)
	if err != nil {
		return 0, wrapDatabaseMutationError("failed to create connector", err)
	}

	cv.Name = connector.Name
	cv.State = connector.State
	cv.Labels = connector.Labels
	cv.Annotations = connector.Annotations
	cv.CreatedAt = connector.CreatedAt
	cv.UpdatedAt = connector.UpdatedAt

	return ResourceChangeAspectCreated | ResourceChangeAspectLabels, nil
}

// UpdateConnectorName renames one live logical connector without changing any
// immutable connector-generation definition rows.
// The name is carried in an implicit label that connections inherit, so a real
// rename records a connector labels change in the resource change outbox.
func (s *service) UpdateConnectorName(ctx context.Context, id apid.ID, name scommon.ResourceName) error {
	if id.IsNil() {
		return errors.New("connector id is required")
	}
	if err := id.ValidatePrefix(apid.PrefixConnector); err != nil {
		return fmt.Errorf("invalid connector id: %w", err)
	}
	if err := name.Validate(); err != nil {
		return fmt.Errorf("invalid connector name: %w", err)
	}

	return s.updateResourceNameAndSelfLabels(
		ctx,
		ConnectorsTable,
		id,
		name,
		ResourceChangeKindConnector,
	)
}

// UpdateConnectorLabels replaces all user-owned labels on a logical connector
// while preserving its system-managed labels.
// Connections carry the connector's labels forward, so a change to its
// effective labels is recorded in the resource change outbox in the same
// transaction.
func (s *service) UpdateConnectorLabels(
	ctx context.Context,
	id apid.ID,
	labels map[string]string,
) (*Connector, error) {
	if id.IsNil() {
		return nil, errors.New("connector id is required")
	}
	if labels != nil {
		if err := smeta.ValidateUserLabels(labels); err != nil {
			return nil, fmt.Errorf("invalid labels: %w", err)
		}
	}

	var result *Connector
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var connector Connector
		err := s.sq.
			Select(connector.cols()...).
			From(ConnectorsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).
			QueryRowContext(ctx).
			Scan(connector.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		merged, now, err := s.replaceUserLabelsInTableTx(
			ctx,
			tx,
			ConnectorsTable,
			sq.Eq{"id": id, "deleted_at": nil},
			connector.Labels,
			labels,
		)
		if err != nil {
			return err
		}

		if err := changes.recordLabelsChange(
			ResourceChangeKindConnector,
			connector.Id,
			connector.Namespace,
			connector.Labels,
			merged,
		); err != nil {
			return err
		}

		connector.Labels = merged
		connector.UpdatedAt = now
		result = &connector

		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// UpdateConnectorAnnotations replaces all annotations on a logical connector.
func (s *service) UpdateConnectorAnnotations(
	ctx context.Context,
	id apid.ID,
	annotations map[string]string,
) (*Connector, error) {
	if id.IsNil() {
		return nil, errors.New("connector id is required")
	}
	if annotations != nil {
		if err := smeta.ValidateAnnotations(annotations); err != nil {
			return nil, fmt.Errorf("invalid annotations: %w", err)
		}
	}

	var result *Connector
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		var connector Connector
		err := s.sq.
			Select(connector.cols()...).
			From(ConnectorsTable).
			Where(sq.Eq{"id": id, "deleted_at": nil}).
			Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
			RunWith(tx).
			QueryRowContext(ctx).
			Scan(connector.fields()...)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		now, err := s.updateAnnotationsInTableTx(
			ctx,
			tx,
			ConnectorsTable,
			sq.Eq{"id": id, "deleted_at": nil},
			annotations,
		)
		if err != nil {
			return err
		}

		if err := changes.recordAnnotationsChange(
			ResourceChangeKindConnector,
			id,
			connector.Namespace,
			connector.Annotations,
			annotations,
		); err != nil {
			return err
		}

		connector.Annotations = Annotations(annotations)
		connector.UpdatedAt = now
		result = &connector

		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}
