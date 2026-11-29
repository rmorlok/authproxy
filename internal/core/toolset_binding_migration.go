package core

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
)

// toolSetBindingMigration pins the assignment and selector revision against
// which a replacement can commit. The binding ID identifies one lifetime. A
// saved capture cannot retarget a replacement binding or overwrite a later one.
type toolSetBindingMigration struct {
	// bindingID is read from the installed binding. Storage generates this ID
	// when the ToolSet is assigned to the connection.
	bindingID apid.ID

	// epoch is the installed binding's counter at capture. Inventory writes
	// advance it, so a migration becomes stale even if a rollback restores the
	// same applied generation.
	epoch uint64

	// appliedGeneration is read from the binding and identifies the generation
	// that supplied its currently installed inventory.
	appliedGeneration uint64

	// selectorRevision is read from the logical ToolSet. It identifies the
	// connection selector used to check eligibility at capture.
	selectorRevision uint64

	// targetGeneration comes from the migration request and selects the
	// primary or active ToolSet generation whose inventory will be applied.
	targetGeneration uint64

	// operationID is a UUID generated when the workflow is enqueued and
	// reused across deliveries to identify its commit receipt. A private
	// synchronous apply can leave it empty.
	operationID string
}

// captureToolSetBindingMigration pins one existing installed binding and checks
// that the requested generation and connection are eligible. It makes no writes
// and does not decrypt or compile the target definition.
func (s *service) captureToolSetBindingMigration(
	ctx context.Context,
	connectionID, toolSetID apid.ID,
	targetGeneration uint64,
) (toolSetBindingMigration, error) {
	if connectionID.IsNil() || connectionID.ValidatePrefix(apid.PrefixConnection) != nil {
		return toolSetBindingMigration{}, fmt.Errorf("%w: a connection ID is required", ErrInvalidArgument)
	}
	if toolSetID.IsNil() || toolSetID.ValidatePrefix(apid.PrefixToolSet) != nil {
		return toolSetBindingMigration{}, fmt.Errorf("%w: a ToolSet ID is required", ErrInvalidArgument)
	}
	if targetGeneration == 0 || targetGeneration > math.MaxInt64 {
		return toolSetBindingMigration{}, fmt.Errorf("%w: target generation must be a positive signed 64-bit integer", ErrInvalidArgument)
	}

	binding, err := s.db.GetToolSetBindingForConnection(ctx, toolSetID, connectionID)
	if err != nil {
		return toolSetBindingMigration{}, mapToolSetMigrationError(err)
	}
	if binding.AppliedGeneration == nil || binding.InventoryRevision == 0 {
		return toolSetBindingMigration{}, fmt.Errorf("%w: binding has no installed inventory", ErrToolSetConflict)
	}

	target, err := s.loadToolSetMigrationTarget(ctx, binding, targetGeneration)
	if err != nil {
		return toolSetBindingMigration{}, err
	}

	return toolSetBindingMigration{
		bindingID:         binding.Id,
		epoch:             binding.Epoch,
		appliedGeneration: *binding.AppliedGeneration,
		selectorRevision:  target.logical.SelectorRevision,
		targetGeneration:  targetGeneration,
	}, nil
}

// applyToolSetBindingMigration prepares the complete explicit inventory outside
// storage locks. The atomic replacement rechecks the capture and any connector
// generation used to validate JavaScript. Failure leaves the installed tools
// active. An eligible request for the already installed generation is read-only.
func (s *service) applyToolSetBindingMigration(
	ctx context.Context,
	migration toolSetBindingMigration,
) (*database.ToolSetBinding, error) {
	binding, err := s.db.GetToolSetBinding(ctx, migration.bindingID)
	if err != nil {
		return nil, mapToolSetMigrationError(err)
	}

	// A worker can lose its activity result after a successful commit. Only
	// this operation's receipt proves completion. Another operation may have
	// installed the same target generation in the meantime.
	if migration.operationID != "" &&
		binding.InventoryOperationID == migration.operationID {
		return binding, nil
	}

	if binding.Epoch != migration.epoch {
		return nil, mapToolSetMigrationError(database.ErrToolSetBindingEpochConflict)
	}

	if binding.AppliedGeneration == nil ||
		*binding.AppliedGeneration != migration.appliedGeneration {
		return nil, mapToolSetMigrationError(database.ErrToolSetBindingGenerationConflict)
	}

	target, err := s.loadToolSetMigrationTarget(ctx, binding, migration.targetGeneration)
	if err != nil {
		return nil, err
	}

	if target.logical.SelectorRevision != migration.selectorRevision {
		return nil, mapToolSetMigrationError(database.ErrToolSetSelectorRevisionConflict)
	}

	if migration.appliedGeneration == migration.targetGeneration {
		return binding, nil
	}

	view, err := s.hydrateToolSet(ctx, target.logical, target.generation)
	if err != nil {
		return nil, err
	}

	plan, err := newToolSetInstallPlan(migration.targetGeneration, &view.definition)
	if errors.Is(err, errToolSetSourceUnsupported) {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if err != nil {
		return nil, err
	}

	install, err := s.inventoryFor(ctx, plan, target.logical, binding, target.connection)
	if err != nil {
		return nil, mapToolSetMigrationError(err)
	}
	if err := s.prepareToolSetMigrationNames(ctx, target.logical, &install); err != nil {
		return nil, err
	}

	// Use the original capture even though the snapshots used for preparation
	// passed the comparisons above. Storage checks them again under locks.
	install.ExpectedEpoch = migration.epoch
	install.ExpectedSelectorRevision = migration.selectorRevision
	install.OperationID = migration.operationID

	replaced, err := s.db.ReplaceExplicitToolSetInventory(ctx, install, migration.appliedGeneration)

	return replaced, mapToolSetMigrationError(err)
}

// prepareToolSetMigrationNames determines which omitted template names should
// reset to the current default. A retained Tool's active revision identifies
// the generation that last supplied its metadata, even if the Tool was retired
// and is absent from the binding's currently applied generation. The epoch
// check at replacement rejects any inventory changes since capture.
func (s *service) prepareToolSetMigrationNames(
	ctx context.Context,
	logical *database.ToolSet,
	install *database.ToolSetInventoryInstall,
) error {
	if !slices.ContainsFunc(install.Tools, func(entry database.PreparedToolSetTool) bool {
		return entry.DefaultName != ""
	}) {
		return nil
	}

	sources, err := s.db.GetToolSetInventorySourceGenerations(ctx, install.BindingId)
	if err != nil {
		return mapToolSetMigrationError(err)
	}

	// Several retained Tools can share the same source generation. Read and
	// decrypt each needed generation once, without recompiling its templates.
	nameSources := make(map[uint64]map[string]bool)
	for i := range install.Tools {
		entry := &install.Tools[i]
		key := entry.Tool.SourceKey
		generation, retained := sources[key]
		if entry.DefaultName == "" || !retained {
			continue
		}

		names, loaded := nameSources[generation]
		if !loaded {
			names, err = s.loadToolSetTemplateNameSources(ctx, logical, generation)
			if err != nil {
				return err
			}
			nameSources[generation] = names
		}

		explicit, found := names[key]
		if !found {
			return fmt.Errorf("toolset %s generation %d has no template for retained tool %q", logical.Id, generation, key)
		}
		if explicit {
			// Supply the resolved name so storage replaces the old name
			// instead of taking the usual omitted-name path.
			entry.Tool.Name = entry.DefaultName
			entry.DefaultName = ""
		}
	}

	return nil
}

// loadToolSetTemplateNameSources records whether each source key in a retained
// generation supplied an explicit name. Archived generations can still supply
// this information for retired Tools, even though they cannot be reapplied.
func (s *service) loadToolSetTemplateNameSources(
	ctx context.Context,
	logical *database.ToolSet,
	generation uint64,
) (map[string]bool, error) {
	row, err := s.db.GetToolSetGeneration(ctx, logical.Id, generation)
	if err != nil {
		return nil, mapToolSetMigrationError(err)
	}
	view, err := s.hydrateToolSet(ctx, logical, row)
	if err != nil {
		return nil, err
	}
	source := view.definition.Source.Explicit
	if source == nil {
		return nil, fmt.Errorf("toolset %s generation %d has no explicit templates for retained tools", logical.Id, generation)
	}
	names := make(map[string]bool, len(source.Tools))
	for _, template := range source.Tools {
		names[template.Key] = template.Metadata != nil && template.Metadata.Name != ""
	}
	return names, nil
}

// toolSetMigrationTarget holds the current input snapshots for preparing one
// inventory. The binding epoch and selector revision are checked separately.
type toolSetMigrationTarget struct {
	logical    *database.ToolSet
	generation *database.ToolSetGeneration
	connection *database.Connection
}

// loadToolSetMigrationTarget reads live parents and verifies readiness,
// current selector membership, and published release state without decryption.
func (s *service) loadToolSetMigrationTarget(
	ctx context.Context,
	binding *database.ToolSetBinding,
	targetGeneration uint64,
) (toolSetMigrationTarget, error) {
	logical, generation, err := s.loadToolSetGeneration(ctx, binding.ToolSetId, targetGeneration)
	if err != nil {
		return toolSetMigrationTarget{}, err
	}

	if generation.State != toolsetschema.ToolSetReleaseStatePrimary &&
		generation.State != toolsetschema.ToolSetReleaseStateActive {
		return toolSetMigrationTarget{}, mapToolSetMigrationError(database.ErrToolSetInventoryGenerationConflict)
	}

	connection, err := s.db.GetConnection(ctx, binding.ConnectionId)
	if err != nil {
		return toolSetMigrationTarget{}, mapToolSetMigrationError(err)
	}

	if connection.State != database.ConnectionStateConfigured {
		return toolSetMigrationTarget{}, mapToolSetMigrationError(database.ErrToolSetInventoryConnectionNotReady)
	}

	matcher, selector, err := logical.ConnectionSelector.Compile(logical.Namespace)
	if err != nil {
		return toolSetMigrationTarget{}, fmt.Errorf("compile ToolSet migration selector: %w", err)
	}

	labels, err := database.ParseLabelSelector(selector)
	if err != nil {
		return toolSetMigrationTarget{}, fmt.Errorf("parse ToolSet migration label selector: %w", err)
	}

	membership := toolSetMembership{namespaceMatcher: matcher, labels: labels}
	if !membership.selects(connection) {
		return toolSetMigrationTarget{}, mapToolSetMigrationError(database.ErrToolSetBindingMembershipConflict)
	}

	return toolSetMigrationTarget{
		logical:    logical,
		generation: generation,
		connection: connection,
	}, nil
}

// mapToolSetMigrationError identifies a stale or ineligible migration as a
// conflict while preserving the cause for internal callers.
func mapToolSetMigrationError(err error) error {
	switch {
	case errors.Is(err, database.ErrToolSetBindingEpochConflict),
		errors.Is(err, database.ErrToolSetBindingGenerationConflict),
		errors.Is(err, database.ErrToolSetBindingInventoryConflict),
		errors.Is(err, database.ErrToolSetBindingMembershipConflict),
		errors.Is(err, database.ErrToolSetSelectorRevisionConflict),
		errors.Is(err, database.ErrToolSetInventoryGenerationConflict),
		errors.Is(err, database.ErrToolSetInventoryConnectionNotReady),
		errors.Is(err, database.ErrToolSetInventoryConnectionChanged):
		return fmt.Errorf("%w: %w", ErrToolSetConflict, err)
	default:
		return mapToolSetDatabaseError(err)
	}
}
