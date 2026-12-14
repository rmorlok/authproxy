package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/config"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
)

var (
	// ErrToolSetBindingInventoryConflict prevents first installation from being
	// used to replace an installed inventory or reuse retained identities, and
	// rejects installed inventory counters that cannot advance.
	ErrToolSetBindingInventoryConflict = errors.New("toolset binding inventory state conflicts")

	// ErrToolSetInventoryGenerationConflict means the target is no longer
	// eligible: first installation requires primary, replacement primary/active.
	ErrToolSetInventoryGenerationConflict = errors.New("toolset inventory generation is no longer eligible")

	// ErrToolSetInventoryConnectionNotReady preserves the prior inventory while
	// the connection is unconfigured or disconnected.
	ErrToolSetInventoryConnectionNotReady = errors.New("toolset inventory connection is not configured")

	// ErrToolSetInventoryConnectionChanged rejects helpers validated against a
	// connector generation the connection no longer uses or that was deleted.
	// Preparation can be retried against the current generation; the prior
	// inventory stays intact. Same-generation edits and re-encryption are allowed.
	ErrToolSetInventoryConnectionChanged = errors.New("toolset inventory connection's connector generation changed")
)

// PreparedToolSetTool pairs a generated identity and its discovery metadata with
// a compiled, encrypted explicit-template definition. The trusted caller supplies
// a provisional fresh ID, exact source key, name, namespace, connection, and
// binding identity. Replacement resolves retained IDs by source key; an omitted
// name retains the existing name. This layer derives parent labels, revision
// numbers, timestamps, and provenance.
// Compilation and encryption must finish before calling the database; definitions
// must retain symbolic configuration references, not resolved connection values.
type PreparedToolSetTool struct {
	Tool Tool

	// DefaultName names a new identity when Tool.Name is omitted. If it is
	// empty, the name defaults to the new ID. Retained identities use their
	// stored name when Tool.Name is omitted, including on restoration.
	DefaultName         common.ResourceName
	EncryptedDefinition encfield.EncryptedField
	DefinitionDigest    string
}

// ToolSetInventoryInstall captures a complete inventory prepared from a
// published explicit ToolSet generation, for first installation or replacement.
// Both nil and empty Tools install an empty inventory. Helper-dependent explicit
// templates can fence the selected connector generation. Remote catalogs need
// additional connection-context fencing and are not supported by these operations.
type ToolSetInventoryInstall struct {
	BindingId                apid.ID
	ExpectedEpoch            uint64
	ExpectedSelectorRevision uint64
	Generation               uint64
	Tools                    []PreparedToolSetTool

	// OperationID is a caller-supplied receipt for this write. Committing
	// without a receipt clears the binding's previous receipt.
	OperationID string

	// ExpectedConnector identifies the version of a connector that was used for
	// validation of this toolset install. Connectors can provide libraries
	// consumed by the toolset definition, and this library can determine if the
	// toolset is valid. Setting this value makes sure that what version is current
	// for a connection doesn't change between validation and when the database
	// transaction commits. This value is optional, and if omitted, no connector-
	// generation validation is done.
	ExpectedConnector *ConnectorGenerationId
}

// prepare detaches and validates the complete batch without database writes or
// changes to caller-owned maps/slices. Source keys are compared exactly. The
// database still checks namespace names and IDs against all retained records.
func (p ToolSetInventoryInstall) prepare(
	ctx context.Context,
) ([]Tool, []*ToolRevision, error) {
	if err := validateToolSetInventoryCapture(
		p.BindingId,
		p.ExpectedEpoch,
		p.ExpectedSelectorRevision,
		p.Generation,
		p.ExpectedConnector,
	); err != nil {
		return nil, nil, err
	}

	tools := make([]Tool, 0, len(p.Tools))
	revisions := make([]*ToolRevision, 0, len(p.Tools))
	keys := map[string]bool{}

	for _, entry := range p.Tools {
		candidate := entry.Tool

		if candidate.BindingId != p.BindingId {
			return nil, nil, errors.New("tool inventory entry must belong to the requested binding")
		}

		candidate.Labels = candidate.Labels.Copy()
		candidate.Annotations = candidate.Annotations.Copy()
		candidate.Verbs = slices.Clone(candidate.Verbs)
		slices.Sort(candidate.Verbs)

		if candidate.Name == "" {
			candidate.Name = entry.DefaultName
		}
		if candidate.Name == "" {
			candidate.Name = common.ResourceName(candidate.Id.String())
		}

		candidate.ActiveRevision = 1
		candidate.CreatedAt = apctx.GetClock(ctx).Now()
		candidate.UpdatedAt = candidate.CreatedAt
		candidate.DeletedAt = nil

		if err := candidate.Validate(); err != nil {
			return nil, nil, err
		}

		if keys[candidate.SourceKey] {
			return nil, nil, errors.New("tool inventory contains duplicate source keys")
		}
		keys[candidate.SourceKey] = true

		revision := newToolRevision(
			ctx,
			&candidate,
			entry.EncryptedDefinition,
			entry.DefinitionDigest,
		)
		generation := p.Generation
		revision.SourceGeneration = &generation
		if err := revision.Validate(); err != nil {
			return nil, nil, err
		}

		tools = append(tools, candidate)
		revisions = append(revisions, revision)
	}

	return tools, revisions, nil
}

// validateToolSetInventoryCapture validates the identities and counters used
// to fence a prepared inventory or its validation outcome.
func validateToolSetInventoryCapture(
	bindingID apid.ID,
	epoch, selectorRevision, generation uint64,
	connector *ConnectorGenerationId,
) error {
	if err := validateToolSetBindingID(bindingID); err != nil {
		return err
	}

	if epoch == 0 || epoch >= math.MaxInt64 {
		return errors.New("expected binding epoch must be positive and allow a signed 64-bit increment")
	}

	if err := validateBindingSelectorRevision(selectorRevision); err != nil {
		return err
	}

	if generation == 0 || generation > math.MaxInt64 {
		return errors.New("toolset inventory generation must be a positive signed 64-bit integer")
	}
	if expected := connector; expected != nil {
		if expected.Id.IsNil() {
			return errors.New("expected connector id is required")
		}
		if err := expected.Id.ValidatePrefix(apid.PrefixConnector); err != nil {
			return fmt.Errorf("expected connector generation: %w", err)
		}
		if expected.Generation == 0 || expected.Generation > math.MaxInt64 {
			return errors.New("expected connector generation must be a positive signed 64-bit integer")
		}
	}
	return nil
}

// toolSetInventoryNamespace checks readiness and both namespace parents after
// locking the ToolSet and Connection. PostgreSQL share locks keep namespace soft
// deletion from racing this inventory write; SQLite's initial parent writes already
// serialize writers. This runs even for empty inventories. It reads no credentials
// or configuration. An optional expected connector generation fences the
// generation used during helper preparation; it does not validate remote catalog context.
func (s *service) toolSetInventoryNamespace(
	ctx context.Context,
	tx *sql.Tx,
	binding *ToolSetBinding,
	expectedConnector *ConnectorGenerationId,
) (string, error) {
	query := s.sq.Select(
		"c.namespace",
		"c.state",
		"c.connector_id",
		"c.connector_generation",
	).
		From(ConnectionsTable+" c").
		Join(ToolSetsTable+" t ON t.id = ?", binding.ToolSetId).
		Join(NamespacesTable + " cn ON cn.path = c.namespace").
		Join(NamespacesTable + " tn ON tn.path = t.namespace").
		Where(sq.Eq{
			"c.id":          binding.ConnectionId,
			"c.deleted_at":  nil,
			"t.deleted_at":  nil,
			"cn.deleted_at": nil,
			"tn.deleted_at": nil,
		})
	if s.cfg.GetProvider() == config.DatabaseProviderPostgres {
		query = query.Suffix("FOR SHARE OF cn, tn")
	}

	var namespace string
	var state ConnectionState
	var connector ConnectorGenerationId
	err := query.
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(&namespace, &state, &connector.Id, &connector.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if state != ConnectionStateConfigured {
		return "", ErrToolSetInventoryConnectionNotReady
	}
	if expectedConnector != nil {
		if connector != *expectedConnector {
			return "", ErrToolSetInventoryConnectionChanged
		}
		if err := s.checkToolSetInventoryConnector(
			ctx,
			tx,
			expectedConnector,
		); err != nil {
			return "", err
		}
	}

	return namespace, nil
}

// checkToolSetInventoryConnector checks that the expected logical connector and
// generation still exist. PostgreSQL share locks prevent their deletion before
// inventory commit; SQLite already serializes writers through the parent writes
// taken earlier in the transaction. Same-generation definition changes, including
// draft edits and re-encryption, do not invalidate the candidate.
func (s *service) checkToolSetInventoryConnector(
	ctx context.Context,
	tx *sql.Tx,
	expected *ConnectorGenerationId,
) error {
	// Connector mutations acquire the logical row before its generation. Take
	// these locks in explicit reads rather than relying on joined row-lock order.
	connectorQuery := s.sq.
		Select("id").
		From(ConnectorsTable).
		Where(sq.Eq{
			"id":         expected.Id,
			"deleted_at": nil,
		})
	if s.cfg.GetProvider() == config.DatabaseProviderPostgres {
		connectorQuery = connectorQuery.Suffix("FOR SHARE")
	}

	var connectorID apid.ID
	err := connectorQuery.
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(&connectorID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrToolSetInventoryConnectionChanged
	}
	if err != nil {
		return err
	}

	query := s.sq.Select("generation").
		From(ConnectorGenerationsTable).
		Where(sq.Eq{
			"connector_id": expected.Id,
			"generation":   expected.Generation,
			"deleted_at":   nil,
		})
	if s.cfg.GetProvider() == config.DatabaseProviderPostgres {
		query = query.Suffix("FOR SHARE")
	}

	var generation uint64
	err = query.
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrToolSetInventoryConnectionChanged
	}
	if err != nil {
		return err
	}

	return nil
}

// InstallExplicitToolSetInventory installs a pending binding's complete first
// inventory and advances its epoch in one transaction. The target must remain
// primary and the captured selector, membership, and binding epoch must still
// match. The binding pins that generation; later publication does not migrate it.
// A supplied connector-generation expectation must match under the connection
// lock so helper validation cannot race a connector migration.
// All failures preserve the prior database state and caller inputs. Installation
// makes the inventory eligible for internal current-definition and candidate
// reads, which do not confer authorization or assert execution readiness.
func (s *service) InstallExplicitToolSetInventory(
	ctx context.Context,
	params ToolSetInventoryInstall,
) (*ToolSetBinding, error) {
	return s.commitExplicitToolSetInventory(ctx, params, 0)
}

// commitExplicitToolSetInventory shares parent locking, readiness, preparation,
// and atomic publication between first installation and explicit replacement.
// expectedGeneration is zero only for the pending-to-installed transition.
func (s *service) commitExplicitToolSetInventory(
	ctx context.Context,
	params ToolSetInventoryInstall,
	expectedGeneration uint64,
) (*ToolSetBinding, error) {
	// Keep one detached expectation for validation and the later locked read.
	if params.ExpectedConnector != nil {
		expected := *params.ExpectedConnector
		params.ExpectedConnector = &expected
	}

	tools, revisions, err := params.prepare(ctx)
	if err != nil {
		return nil, err
	}

	// Capture immutable parent IDs, then reread the assignment after locking
	// those parents in the same order as membership creation/removal.
	identity, err := s.getToolSetBinding(
		ctx,
		s.db,
		sq.Eq{"b.id": params.BindingId},
		false, // requireLiveParents
	)
	if err != nil {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	changes := s.resourceChangeRecorderForTx(ctx, tx)

	binding, err := s.lockToolSetInventoryBinding(
		ctx,
		tx,
		identity,
		params.ExpectedEpoch,
		params.ExpectedSelectorRevision,
	)
	if err != nil {
		return nil, err
	}

	if expectedGeneration == 0 {
		if binding.AppliedGeneration != nil || binding.InventoryRevision != 0 {
			return nil, ErrToolSetBindingInventoryConflict
		}
	} else {
		if binding.AppliedGeneration == nil || *binding.AppliedGeneration != expectedGeneration {
			return nil, ErrToolSetBindingGenerationConflict
		}
		if binding.InventoryRevision == 0 || binding.InventoryRevision >= math.MaxInt64 {
			return nil, ErrToolSetBindingInventoryConflict
		}
	}

	namespace, err := s.toolSetInventoryNamespace(ctx, tx, binding, params.ExpectedConnector)
	if err != nil {
		return nil, err
	}

	// Include tombstones so a returning source key recovers its original ID and
	// revision sequence. A pending binding may not reuse any retained inventory.
	existing, err := s.lockToolSetInventory(ctx, tx, binding.Id)
	if err != nil {
		return nil, err
	}
	if expectedGeneration == 0 && len(existing) != 0 {
		return nil, ErrToolSetBindingInventoryConflict
	}

	if err := s.checkToolSetInventoryGeneration(
		ctx,
		tx,
		binding.ToolSetId,
		params.Generation,
		expectedGeneration != 0, // allowActive
	); err != nil {
		return nil, err
	}

	if err := resolveToolSetInventoryIdentities(
		params,
		tools,
		revisions,
		existing,
	); err != nil {
		return nil, err
	}

	// Validate every parent assignment and derive metadata before inserting any
	// definitions. SQL uniqueness failures still roll back the entire batch.
	for i := range tools {
		if tools[i].ConnectionId != binding.ConnectionId ||
			tools[i].Namespace != namespace {
			return nil, errors.New("tool inventory entry must use the binding connection and namespace")
		}

		if err := s.populateToolLabels(ctx, tx, &tools[i], true); err != nil {
			return nil, err
		}
	}

	if expectedGeneration != 0 {
		// Release all owned names before restoring the new complete inventory,
		// permitting swaps and reuse of removed names in the same transaction.
		// Already-retired rows keep their original removal timestamp and history.
		now := apctx.GetClock(ctx).Now()
		_, err = s.sq.
			Update(ToolsTable).
			Set("deleted_at", now).
			Set("updated_at", now).
			Where(sq.Eq{"binding_id": binding.Id, "deleted_at": nil}).
			RunWith(tx).
			ExecContext(ctx)
		if err != nil {
			return nil, wrapDatabaseMutationError("failed to retire prior tool inventory", err)
		}
	}

	for i := range tools {
		previous, retained := existing[tools[i].SourceKey]
		if err := s.writeToolSetInventoryEntry(ctx, tx, &tools[i], revisions[i], previous, retained); err != nil {
			return nil, err
		}
	}

	if err := recordToolSetInventoryChanges(changes, existing, tools); err != nil {
		return nil, err
	}

	var result ToolSetBinding
	err = s.sq.
		Update(ToolSetBindingsTable).
		Set("applied_generation", params.Generation).
		Set("inventory_revision", sq.Expr("inventory_revision + 1")).
		Set("inventory_operation_id", params.OperationID).
		Set("pending_validation_failure", nil).
		Set("epoch", sq.Expr("epoch + 1")).
		Set("updated_at", apctx.GetClock(ctx).Now()).
		Where(sq.Eq{
			"id":                 binding.Id,
			"epoch":              params.ExpectedEpoch,
			"applied_generation": binding.AppliedGeneration,
			"inventory_revision": binding.InventoryRevision,
			"deleted_at":         nil,
		}).
		Suffix("RETURNING " + strings.Join(result.cols(), ", ")).
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(result.fields()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrToolSetBindingEpochConflict
	}
	if err != nil {
		return nil, fmt.Errorf("failed to install toolset inventory: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, wrapDatabaseMutationError("failed to commit toolset inventory", err)
	}
	changes.committed()

	return &result, nil
}

// lockToolSetInventoryBinding locks the parents in membership order, checks
// the current selector, and rereads the binding to validate the captured epoch.
// Callers supply the immutable identity read before starting the transaction.
func (s *service) lockToolSetInventoryBinding(
	ctx context.Context,
	tx *sql.Tx,
	identity *ToolSetBinding,
	epoch, expectedSelectorRevision uint64,
) (*ToolSetBinding, error) {
	membership, err := s.lockToolSetBindingMembership(
		ctx,
		tx,
		identity.ToolSetId,
		identity.ConnectionId,
	)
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

	binding, err := s.getToolSetBinding(ctx, tx, sq.Eq{"b.id": identity.Id}, false)
	if err != nil {
		return nil, err
	}

	if binding.Epoch != epoch {
		return nil, ErrToolSetBindingEpochConflict
	}
	return binding, nil
}

// checkToolSetInventoryGeneration verifies eligibility while the logical
// ToolSet is locked. Only a replacement may use an active nonprimary release.
func (s *service) checkToolSetInventoryGeneration(
	ctx context.Context,
	tx *sql.Tx,
	toolSetID apid.ID,
	generation uint64,
	allowActive bool,
) error {
	var state toolsetschema.ToolSetReleaseState
	err := s.sq.
		Select("state").
		From(ToolSetGenerationsTable).
		Where(sq.Eq{
			"tool_set_id": toolSetID,
			"generation":  generation,
			"deleted_at":  nil,
		}).
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if state != toolsetschema.ToolSetReleaseStatePrimary &&
		(!allowActive || state != toolsetschema.ToolSetReleaseStateActive) {
		return ErrToolSetInventoryGenerationConflict
	}
	return nil
}

// recordToolSetInventoryChanges records the net change to each Tool an
// inventory replacement touched. existing is the binding's Tools before the
// replacement, keyed by source key and including tombstones; installed is the
// new complete inventory. The replacement retires every live Tool before
// rewriting the inventory, but only the net effect is recorded: each installed
// Tool is created, restored or updated (see toolChangeAspects), and each
// previously live Tool absent from the new inventory is deleted.
func recordToolSetInventoryChanges(
	changes *resourceChangeRecorder,
	existing map[string]Tool,
	installed []Tool,
) error {
	kept := make(map[string]bool, len(installed))
	for i := range installed {
		tool := &installed[i]
		kept[tool.SourceKey] = true

		var previous *Tool
		if prior, ok := existing[tool.SourceKey]; ok {
			previous = &prior
		}
		if err := changes.recordChange(
			ResourceChangeKindTool,
			tool.Id,
			tool.Namespace,
			toolChangeAspects(previous, tool),
		); err != nil {
			return err
		}
	}

	// Sort for a stable recording order, which keeps outbox ids predictable.
	sourceKeys := slices.Sorted(maps.Keys(existing))
	for _, sourceKey := range sourceKeys {
		prior := existing[sourceKey]
		if kept[sourceKey] || prior.DeletedAt != nil {
			continue
		}
		if err := changes.recordChange(
			ResourceChangeKindTool,
			prior.Id,
			prior.Namespace,
			ResourceChangeAspectDeleted,
		); err != nil {
			return err
		}
	}

	return nil
}
