package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	namespaceschema "github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	"github.com/rmorlok/authproxy/internal/util"
)

// ToolSetBindingsTable stores the lifetime of a ToolSet-to-connection assignment.
const ToolSetBindingsTable = "tool_set_bindings"

var (
	// ErrToolSetBindingEpochConflict means a worker's captured binding is stale.
	ErrToolSetBindingEpochConflict = errors.New("toolset binding epoch changed")

	// ErrToolSetBindingMembershipConflict means current namespace/label matching
	// contradicts the requested creation or removal. Recompute desired membership.
	ErrToolSetBindingMembershipConflict = errors.New("toolset binding membership changed")
)

// ToolSetBinding is an internal assignment identity, initially pending inventory
// installation. It is not a public resource or an execution grant. Removing and
// recreating the same pair allocates a new ID; a removed ID is never revived.
// Applied generation and inventory revision change together with the complete
// generated inventory, never independently through membership operations.
type ToolSetBinding struct {
	Id           apid.ID
	ToolSetId    apid.ID
	ConnectionId apid.ID

	// Epoch starts at one and advances on inventory installation and removal.
	// Future inventory and context changes must advance it too.
	// It protects one assignment's lifetime, not the lifetime of the parent pair.
	Epoch     uint64
	CreatedAt time.Time
	UpdatedAt time.Time
	DeletedAt *time.Time

	// AppliedGeneration is nil until the first complete inventory is installed.
	// Removed bindings retain their last installed generation for inspection.
	AppliedGeneration *uint64
	// InventoryRevision is zero while pending and advances with complete
	// inventories. It differs from Epoch, which also advances on removal.
	InventoryRevision uint64
	// InventoryOperationID is the internal receipt for the last committed
	// inventory write. It is empty when that write did not supply an ID.
	InventoryOperationID string
	// PendingValidationFailure records an authored template validation failure
	// for this pending binding. Nil means no failure is recorded.
	PendingValidationFailure *ToolSetBindingValidationFailure
}

// ToolSetBindingValidationFailure captures the inputs that produced a
// deterministic authored-template validation failure. It stores no error text.
type ToolSetBindingValidationFailure struct {
	// Generation is the ToolSet generation whose template failed validation.
	Generation uint64 `json:"generation"`
	// SelectorRevision is the ToolSet selector revision used for the binding.
	SelectorRevision uint64 `json:"selectorRevision"`
	// ConnectorID is the logical Connector used by the binding's connection.
	ConnectorID apid.ID `json:"connectorId"`
	// ConnectorGeneration is the Connector version used for validation.
	ConnectorGeneration uint64 `json:"connectorGeneration"`
	// ObservedAt is when the failure was first recorded for this input context.
	ObservedAt time.Time `json:"observedAt"`
}

// Value stores the validation failure as JSON for either provider.
func (f ToolSetBindingValidationFailure) Value() (driver.Value, error) {
	data, err := json.Marshal(f)
	return string(data), err
}

// Scan decodes either provider's JSON representation. The binding's nullable
// pointer field handles SQL NULL directly.
func (f *ToolSetBindingValidationFailure) Scan(src any) error {
	var data []byte
	switch value := src.(type) {
	case string:
		data = []byte(value)
	case []byte:
		data = value
	default:
		return fmt.Errorf("ToolSetBindingValidationFailure: cannot scan %T", src)
	}

	return json.Unmarshal(data, f)
}

// cols lists binding columns in migration order, matching fields and values.
func (b *ToolSetBinding) cols() []string {
	return []string{
		"id",
		"tool_set_id",
		"connection_id",
		"epoch",
		"created_at",
		"updated_at",
		"deleted_at",
		"applied_generation",
		"inventory_revision",
		"inventory_operation_id",
		"pending_validation_failure",
	}
}

// fields supplies destinations for scanning one internal assignment.
func (b *ToolSetBinding) fields() []any {
	return []any{
		&b.Id,
		&b.ToolSetId,
		&b.ConnectionId,
		&b.Epoch,
		&b.CreatedAt,
		&b.UpdatedAt,
		&b.DeletedAt,
		&b.AppliedGeneration,
		&b.InventoryRevision,
		&b.InventoryOperationID,
		&b.PendingValidationFailure,
	}
}

// values supplies the complete assignment row for insertion.
func (b *ToolSetBinding) values() []any {
	return []any{
		b.Id,
		b.ToolSetId,
		b.ConnectionId,
		b.Epoch,
		b.CreatedAt,
		b.UpdatedAt,
		b.DeletedAt,
		b.AppliedGeneration,
		b.InventoryRevision,
		b.InventoryOperationID,
		b.PendingValidationFailure,
	}
}

// Validate checks typed identities, counters in the shared SQL range, and the
// paired pending/installed state of the applied generation and inventory.
// Current parent liveness and membership require transactional database checks.
func (b *ToolSetBinding) Validate() error {
	if b == nil {
		return errors.New("toolset binding is required")
	}

	if err := validateToolSetBindingID(b.Id); err != nil {
		return err
	}

	if err := validateToolSetBindingParents(b.ToolSetId, b.ConnectionId); err != nil {
		return err
	}

	if b.Epoch == 0 || b.Epoch > math.MaxInt64 {
		return errors.New("toolset binding epoch must be a positive signed 64-bit integer")
	}

	if b.AppliedGeneration == nil {
		if b.InventoryRevision != 0 {
			return errors.New("pending toolset binding must have inventory revision zero")
		}
	} else {
		if *b.AppliedGeneration == 0 || *b.AppliedGeneration > math.MaxInt64 {
			return errors.New("applied toolset generation must be a positive signed 64-bit integer")
		}
		if b.InventoryRevision == 0 || b.InventoryRevision > math.MaxInt64 {
			return errors.New("installed toolset inventory revision must be a positive signed 64-bit integer")
		}
	}

	return nil
}

// validateToolSetBindingID rejects absent IDs and IDs of public parent resources.
func validateToolSetBindingID(id apid.ID) error {
	if id.IsNil() {
		return errors.New("toolset binding id is required")
	}

	return id.ValidatePrefix(apid.PrefixToolSetBinding)
}

// validateToolSetBindingParents checks the immutable typed parent identities.
func validateToolSetBindingParents(toolSetId, connectionId apid.ID) error {
	if err := validateToolSetID(toolSetId); err != nil {
		return err
	}

	if connectionId.IsNil() {
		return errors.New("connection id is required")
	}

	return connectionId.ValidatePrefix(apid.PrefixConnection)
}

// validateBindingSelectorRevision rejects missing or unrepresentable snapshots.
func validateBindingSelectorRevision(revision uint64) error {
	if revision == 0 || revision > math.MaxInt64 {
		return errors.New("expected selector revision must be a positive signed 64-bit integer")
	}

	return nil
}

// toolSetBindingMembership is what lockToolSetBindingMembership reads about a
// binding's parents while holding their locks. It stays accurate until the
// transaction ends.
type toolSetBindingMembership struct {
	// selectorRevision is the ToolSet's current selector revision.
	selectorRevision uint64
	// selected reports whether the ToolSet's selector currently matches the
	// connection. It is always false when a parent is deleted.
	selected bool
	// parentsLive is false when the ToolSet or the connection is deleted.
	parentsLive bool
	// connectionNamespace is the connection's namespace, used to record the
	// connection's change when the binding is created or removed.
	connectionNamespace string
}

// lockToolSetBindingMembership locks both parents, in ToolSet then Connection
// order, before any transaction reads. The neutral writes preserve metadata and
// avoid SQLite read-to-write upgrades. Current persisted labels and selector
// policy remain stable until commit, even if a label update is queued elsewhere.
// Deleted parents are included so cleanup remains possible; in that case no
// selector is compiled and parentsLive is false. No credential/config data is read.
// A missing parent row returns ErrNotFound.
func (s *service) lockToolSetBindingMembership(
	ctx context.Context,
	tx *sql.Tx,
	toolSetId apid.ID,
	connectionId apid.ID,
) (toolSetBindingMembership, error) {
	for _, parent := range []struct {
		table string
		id    apid.ID
	}{
		{ToolSetsTable, toolSetId},
		{ConnectionsTable, connectionId},
	} {
		result, err := s.sq.
			Update(parent.table).
			Set("id", parent.id).
			Where(sq.Eq{"id": parent.id}).
			RunWith(tx).
			ExecContext(ctx)
		if err != nil {
			return toolSetBindingMembership{}, err
		}

		count, err := result.RowsAffected()
		if err != nil {
			return toolSetBindingMembership{}, err
		}
		if count == 0 {
			return toolSetBindingMembership{}, ErrNotFound
		}
	}

	var toolSet ToolSet
	err := s.sq.
		Select(
			"namespace",
			"connection_selector",
			"selector_revision",
			"deleted_at",
		).
		From(ToolSetsTable).
		Where(sq.Eq{"id": toolSetId}).
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(
			&toolSet.Namespace,
			(*toolSetSelectorDB)(&toolSet.ConnectionSelector),
			&toolSet.SelectorRevision,
			&toolSet.DeletedAt,
		)
	if err != nil {
		return toolSetBindingMembership{}, err
	}

	var connection Connection
	err = s.sq.
		Select(
			"namespace",
			"labels",
			"deleted_at",
		).
		From(ConnectionsTable).
		Where(sq.Eq{"id": connectionId}).
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(
			&connection.Namespace,
			&connection.Labels,
			&connection.DeletedAt,
		)
	if err != nil {
		return toolSetBindingMembership{}, err
	}

	membership := toolSetBindingMembership{
		selectorRevision:    toolSet.SelectorRevision,
		connectionNamespace: connection.Namespace,
	}
	if toolSet.DeletedAt != nil || connection.DeletedAt != nil {
		return membership, nil
	}

	namespaceMatcher, labelSelector, err := toolSet.ConnectionSelector.Compile(toolSet.Namespace)
	if err != nil {
		return toolSetBindingMembership{}, err
	}

	labels, err := ParseLabelSelector(labelSelector)
	if err != nil {
		return toolSetBindingMembership{}, err
	}

	membership.parentsLive = true
	membership.selected = namespaceschema.Matches(namespaceMatcher, connection.Namespace) &&
		labels.Matches(connection.Labels)

	return membership, nil
}

// CreateToolSetBinding creates a fresh pending identity only when both parents
// are live and current labels match the expected selector policy. Setup, health,
// and primary-generation readiness do not prevent recording pending membership.
// An existing live pair returns ErrDuplicate; this never revives a tombstone.
// The new binding is recorded as a Membership change on its connection, in the
// same transaction.
func (s *service) CreateToolSetBinding(
	ctx context.Context,
	toolSetId apid.ID,
	connectionId apid.ID,
	expectedSelectorRevision uint64,
) (*ToolSetBinding, error) {
	if err := validateToolSetBindingParents(toolSetId, connectionId); err != nil {
		return nil, err
	}
	if err := validateBindingSelectorRevision(expectedSelectorRevision); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	changes := s.resourceChangeRecorderForTx(ctx, tx)

	membership, err := s.lockToolSetBindingMembership(ctx, tx, toolSetId, connectionId)
	if err != nil {
		return nil, err
	}
	if !membership.parentsLive {
		return nil, ErrNotFound
	}
	if membership.selectorRevision != expectedSelectorRevision {
		return nil, ErrToolSetSelectorRevisionConflict
	}
	if !membership.selected {
		return nil, ErrToolSetBindingMembershipConflict
	}

	now := apctx.GetClock(ctx).Now()
	result := ToolSetBinding{
		Id:           apid.New(apid.PrefixToolSetBinding),
		ToolSetId:    toolSetId,
		ConnectionId: connectionId,
		Epoch:        1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	_, err = s.sq.
		Insert(ToolSetBindingsTable).
		Columns(result.cols()...).
		Values(result.values()...).
		RunWith(tx).
		ExecContext(ctx)
	if err != nil {
		return nil, wrapDatabaseMutationError("failed to create toolset binding", err)
	}

	// A binding is not a resource, so its creation is its connection's
	// membership change: the connection now belongs to one more ToolSet. It is
	// deliberately not State, which the ToolSet subscriber reconciles on, so
	// creating a binding does not queue another membership pass.
	if err := changes.recordChange(
		ResourceChangeKindConnection,
		connectionId,
		membership.connectionNamespace,
		ResourceChangeAspectMembership,
	); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, wrapDatabaseMutationError("failed to commit toolset binding", err)
	}
	changes.committed()

	return &result, nil
}

// getToolSetBinding reads an undeleted assignment through the supplied runner.
// Public getters require live parents; cleanup uses the raw identity even after
// parent deletion. Conditions use the b alias and must select a unique row.
func (s *service) getToolSetBinding(
	ctx context.Context,
	runner sq.BaseRunner,
	where sq.Eq,
	requireLiveParents bool,
) (*ToolSetBinding, error) {
	var result ToolSetBinding

	columns := util.PrependStringToAll("b.", result.cols())
	query := s.sq.
		Select(columns...).
		From(ToolSetBindingsTable + " b").
		Where(where).
		Where(sq.Eq{"b.deleted_at": nil})
	if requireLiveParents {
		query = query.
			Join(ToolSetsTable + " t ON t.id = b.tool_set_id").
			Join(ConnectionsTable + " c ON c.id = b.connection_id").
			Where(sq.Eq{"t.deleted_at": nil, "c.deleted_at": nil})
	}
	err := query.
		RunWith(runner).
		QueryRowContext(ctx).
		Scan(result.fields()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// GetToolSetBinding finds an assignment by its internal lifetime identity.
// A selector change alone does not hide it; reconciliation performs removal.
func (s *service) GetToolSetBinding(
	ctx context.Context,
	id apid.ID,
) (*ToolSetBinding, error) {
	if err := validateToolSetBindingID(id); err != nil {
		return nil, err
	}
	return s.getToolSetBinding(ctx, s.db, sq.Eq{"b.id": id}, true)
}

// GetToolSetBindingForConnection returns the live assignment for one parent pair.
func (s *service) GetToolSetBindingForConnection(
	ctx context.Context,
	toolSetId apid.ID,
	connectionId apid.ID,
) (*ToolSetBinding, error) {
	if err := validateToolSetBindingParents(toolSetId, connectionId); err != nil {
		return nil, err
	}
	return s.getToolSetBinding(ctx, s.db, sq.Eq{
		"b.tool_set_id":   toolSetId,
		"b.connection_id": connectionId,
	}, true)
}

// DeleteToolSetBinding retires the captured assignment only if membership no
// longer matches the expected current selector, or a parent has been deleted.
// Deleted-parent cleanup ignores expectedSelectorRevision (including zero).
// Epoch is always checked and incremented atomically; an old identity can never
// remove a later assignment for the same pair. Live generated Tools are retired
// in the same transaction, releasing their names while retaining source-key
// tombstones and revision history. Installed generation/revision markers remain
// as inspection history; removal does not publish a replacement inventory.
// The removal is recorded as a Membership change on the connection, even when the
// connection is deleted, alongside a Deleted change for each retired Tool.
func (s *service) DeleteToolSetBinding(
	ctx context.Context,
	id apid.ID,
	expectedEpoch uint64,
	expectedSelectorRevision uint64,
) error {
	if err := validateToolSetBindingID(id); err != nil {
		return err
	}
	if expectedEpoch == 0 || expectedEpoch >= math.MaxInt64 {
		return errors.New("expected binding epoch must be positive and allow a signed 64-bit increment")
	}
	// Read immutable parent IDs outside the transaction, then lock them before
	// its first read. The binding is re-read and fenced after those locks.
	identity, err := s.getToolSetBinding(ctx, s.db, sq.Eq{"b.id": id}, false)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	changes := s.resourceChangeRecorderForTx(ctx, tx)

	membership, err := s.lockToolSetBindingMembership(ctx, tx, identity.ToolSetId, identity.ConnectionId)
	if err != nil {
		return err
	}

	current, err := s.getToolSetBinding(ctx, tx, sq.Eq{"b.id": id}, false)
	if err != nil {
		return err
	}

	if current.Epoch != expectedEpoch {
		return ErrToolSetBindingEpochConflict
	}
	if membership.parentsLive {
		if err := validateBindingSelectorRevision(expectedSelectorRevision); err != nil {
			return err
		}
		if membership.selectorRevision != expectedSelectorRevision {
			return ErrToolSetSelectorRevisionConflict
		}
		if membership.selected {
			return ErrToolSetBindingMembershipConflict
		}
	}

	now := apctx.GetClock(ctx).Now()
	result, err := s.sq.
		Update(ToolSetBindingsTable).
		Set("epoch", sq.Expr("epoch + 1")).
		Set("deleted_at", now).
		Set("updated_at", now).
		Where(sq.Eq{"id": id, "epoch": expectedEpoch, "deleted_at": nil}).
		RunWith(tx).
		ExecContext(ctx)
	if err != nil {
		return fmt.Errorf("failed to remove toolset binding: %w", err)
	}

	count, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if count == 0 {
		return ErrToolSetBindingEpochConflict
	}

	// Each retired Tool is a resource of its own, so each records its deletion.
	_, err = changes.updateAndRecordEach(
		s.sq.
			Update(ToolsTable).
			Set("deleted_at", now).
			Set("updated_at", now).
			Where(sq.Eq{"binding_id": id, "deleted_at": nil}),
		ResourceChangeKindTool,
		ResourceChangeAspectDeleted,
	)
	if err != nil {
		return fmt.Errorf("failed to retire toolset binding inventory: %w", err)
	}

	// The binding's removal is its connection's membership change: the
	// connection left a ToolSet. A deleted connection records it too, so a
	// subscriber tracking membership sees every binding end.
	if err := changes.recordChange(
		ResourceChangeKindConnection,
		identity.ConnectionId,
		membership.connectionNamespace,
		ResourceChangeAspectMembership,
	); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit toolset binding removal: %w", err)
	}
	changes.committed()

	return nil
}
