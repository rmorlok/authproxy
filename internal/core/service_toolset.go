package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

// GetToolSet returns the default projection of a live ToolSet.
func (s *service) GetToolSet(
	ctx context.Context,
	id apid.ID,
) (iface.ToolSet, error) {
	logical, err := s.db.GetToolSet(ctx, id)
	if err != nil {
		return nil, mapToolSetDatabaseError(err)
	}

	return s.defaultToolSetView(ctx, logical)
}

// GetToolSetGeneration returns one live generation with the current selector.
func (s *service) GetToolSetGeneration(
	ctx context.Context,
	id apid.ID,
	generation uint64,
) (iface.ToolSet, error) {
	logical, row, err := s.loadToolSetGeneration(ctx, id, generation)
	if err != nil {
		return nil, err
	}

	return s.hydrateToolSet(ctx, logical, row)
}

// CreateToolSet validates and compiles the first generation before creating
// anything, then creates the logical ToolSet and its generation-1 draft, and
// publishes it when primary is requested. Server-owned status is rejected.
// Each write records its ToolSet change in the resource change outbox, and the
// ToolSet change subscriber reconciles membership from those changes. A
// draft-only ToolSet is reconciled too, recording which connections are waiting
// for a first primary.
func (s *service) CreateToolSet(
	ctx context.Context,
	resource *toolsetschema.ToolSet,
) (iface.ToolSet, error) {
	if resource == nil {
		return nil, fmt.Errorf("%w: toolset is required", ErrInvalidArgument)
	}
	if err := resource.ValidateFor(meta.ValidationModeCreate, nil); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}

	id := apid.New(apid.PrefixToolSet)
	candidate := resource.ApplyAPICreateDefaults(id)

	publish := candidate.Spec.Release.DesiredState == toolsetschema.ToolSetReleaseStatePrimary
	encrypted, err := s.prepareToolSetDefinition(
		ctx,
		candidate.Metadata.Namespace,
		&candidate.Spec.Definition,
		publish,
	)
	if err != nil {
		return nil, err
	}

	logical := &database.ToolSet{
		Id:                 id,
		Namespace:          candidate.Metadata.Namespace,
		Name:               candidate.Metadata.Name,
		Labels:             database.Labels(candidate.Metadata.Labels),
		Annotations:        database.Annotations(candidate.Metadata.Annotations),
		ConnectionSelector: *candidate.Spec.ConnectionSelector,
	}
	if err := s.db.CreateToolSet(ctx, logical); err != nil {
		return nil, mapToolSetDatabaseError(err)
	}

	// The logical record and its first generation are separate transactions.
	// Without a generation the ToolSet could never be read, so remove it if the
	// generation cannot be created. The generation and its publication commit
	// together.
	release, err := s.db.WriteToolSetRelease(ctx, id, database.ToolSetReleaseWrite{
		NewDraftDefinition: &encrypted,
		Publish:            publish,
	})
	if err != nil {
		if deleteErr := s.db.DeleteToolSet(ctx, id); deleteErr != nil {
			s.logger.Error("failed to remove toolset after its first generation failed", "id", id, "error", deleteErr)
		}
		return nil, mapToolSetDatabaseError(err)
	}

	return &ToolSet{
		logical:    *release.ToolSet,
		generation: *release.Generation,
		definition: candidate.Spec.Definition,
	}, nil
}

// UpdateToolSet applies a patch through the logical endpoint. Metadata and
// selector changes apply to the logical record and never create a generation.
// Definition or release changes edit the draft, creating one from the newest
// generation when needed, and publish it when primary is requested. Primary
// intent without a definition is a no-op while a primary exists, matching the
// ToolSet generation policy; pending drafts publish through the generation
// endpoint, or by resending their definition with primary intent.
//
// The ToolSet change subscriber may run a membership pass as soon as any write
// commits, so the selector change, any draft write and the publication commit
// together in one WriteToolSetRelease. Committed apart, a pass between them
// could install the outgoing primary under the new selector, or the new
// primary under the old one, and binding pins would keep either. A stale
// selector or draft revision therefore rolls back the whole release.
// Definitions are validated, compiled and encrypted before that write. The
// metadata write is separate, since it never affects membership.
func (s *service) UpdateToolSet(
	ctx context.Context,
	id apid.ID,
	patch *toolsetschema.ToolSetPatch,
) (iface.ToolSet, error) {
	if patch == nil {
		return nil, fmt.Errorf("%w: toolset patch is required", ErrInvalidArgument)
	}
	if patch.Metadata != nil && patch.Metadata.Generation != nil {
		return nil, fmt.Errorf("%w: metadata.generation can only be addressed through a toolset generation endpoint", ErrInvalidArgument)
	}

	logical, err := s.db.GetToolSet(ctx, id)
	if err != nil {
		return nil, mapToolSetDatabaseError(err)
	}
	current, err := s.defaultToolSetView(ctx, logical)
	if err != nil {
		return nil, err
	}

	desired, err := patch.ApplyTo(current.GetResource(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}

	// Projected labels include system labels; only the user portion is authored.
	currentUserLabels, _ := database.SplitUserAndApxyLabels(logical.Labels)
	desiredUserLabels, _ := database.SplitUserAndApxyLabels(database.Labels(desired.Metadata.Labels))
	if desired.Metadata.Name != logical.Name ||
		!maps.Equal(currentUserLabels, desiredUserLabels) ||
		!maps.Equal(map[string]string(logical.Annotations), desired.Metadata.Annotations) {
		if logical, err = s.db.UpdateToolSetMetadata(
			ctx,
			id,
			desired.Metadata.Name,
			desiredUserLabels,
			desired.Metadata.Annotations,
		); err != nil {
			return nil, mapToolSetDatabaseError(err)
		}
	}

	// Identical selectors are skipped so a repeated apply does not advance the
	// selector revision and restart membership work.
	var selector *toolSetSelectorChange
	if patch.Spec.HasConnectionSelector() {
		replacement := defaultToolSetSelector(
			*desired.Spec.ConnectionSelector,
			logical.Namespace,
		)
		if !reflect.DeepEqual(replacement, logical.ConnectionSelector) {
			selector = &toolSetSelectorChange{
				selector:         replacement,
				expectedRevision: logical.SelectorRevision,
			}
		}
	}

	return s.applyToolSetRelease(ctx, patch, logical, current, desired, selector)
}

// toolSetSelectorChange is a connection selector replacement to commit with a
// release, guarded by the selector revision the request read.
type toolSetSelectorChange struct {
	selector         toolsetschema.ConnectionSelector
	expectedRevision uint64
}

// apply adds the selector change to w. A nil change adds nothing.
func (c *toolSetSelectorChange) apply(w *database.ToolSetReleaseWrite) {
	if c == nil {
		return
	}
	w.Selector = &c.selector
	w.ExpectedSelectorRevision = c.expectedRevision
}

// applyToolSetRelease applies the selector, definition and release parts of
// an UpdateToolSet patch in one write and returns the view the patch responds
// with. Without a definition or a release change, or with primary intent
// while a primary already exists, it writes only the selector, if any, and
// returns the default view. Otherwise it edits the existing draft, or creates
// one from the newest generation, and publishes it when primary is requested.
func (s *service) applyToolSetRelease(
	ctx context.Context,
	patch *toolsetschema.ToolSetPatch,
	logical *database.ToolSet,
	current *ToolSet,
	desired *toolsetschema.ToolSet,
	selector *toolSetSelectorChange,
) (iface.ToolSet, error) {
	hasDefinition := patch.Spec.HasDefinition()
	hasDesiredState := patch.Spec.HasRelease() && patch.Spec.Release.HasDesiredState()
	if !hasDefinition && (!hasDesiredState ||
		desired.Spec.Release.DesiredState == toolsetschema.ToolSetReleaseStatePrimary &&
			current.GetState() == toolsetschema.ToolSetReleaseStatePrimary) {
		if selector != nil {
			var w database.ToolSetReleaseWrite
			selector.apply(&w)
			release, err := s.db.WriteToolSetRelease(ctx, logical.Id, w)
			if err != nil {
				return nil, mapToolSetDatabaseError(err)
			}
			logical = release.ToolSet
		}
		return s.defaultToolSetView(ctx, logical)
	}

	draft, err := s.db.GetToolSetGenerationByState(
		ctx,
		logical.Id,
		toolsetschema.ToolSetReleaseStateDraft,
	)
	if errors.Is(err, database.ErrNotFound) {
		// There is no draft to edit, so the new draft starts from the newest
		// generation's definition unless the patch replaces it.
		source, err := s.newestToolSetView(ctx, logical)
		if err != nil {
			return nil, err
		}
		definition := &source.definition
		if hasDefinition {
			definition = &desired.Spec.Definition
		}

		// desired inherits the projected generation's release intent, which is
		// primary for a published source. A new draft stays a draft unless the
		// patch itself requests publication.
		state := toolsetschema.ToolSetReleaseStateDraft
		if hasDesiredState {
			state = desired.Spec.Release.DesiredState
		}
		return s.createToolSetDraft(ctx, logical, definition, state, selector)
	}
	if err != nil {
		return nil, mapToolSetDatabaseError(err)
	}

	draftView, err := s.hydrateToolSet(ctx, logical, draft)
	if err != nil {
		return nil, err
	}

	draftDesired, err := generationPatch(patch).ApplyTo(draftView.GetResource(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}

	return s.writeToolSetDraft(
		ctx,
		logical,
		draft,
		&draftDesired.Spec.Definition,
		hasDefinition,
		draftDesired.Spec.Release.DesiredState,
		selector,
	)
}

// CreateToolSetGeneration creates a draft from the newest generation, applying
// an optional generation patch that may replace the definition and request
// publication. Metadata and selector changes are rejected because they belong
// to the logical endpoint.
func (s *service) CreateToolSetGeneration(
	ctx context.Context,
	id apid.ID,
	patch *toolsetschema.ToolSetPatch,
) (iface.ToolSet, error) {
	if err := validateGenerationPatch(patch); err != nil {
		return nil, err
	}

	logical, err := s.db.GetToolSet(ctx, id)
	if err != nil {
		return nil, mapToolSetDatabaseError(err)
	}

	if _, err := s.db.GetToolSetGenerationByState(
		ctx,
		id,
		toolsetschema.ToolSetReleaseStateDraft,
	); err == nil {
		return nil, ErrDraftAlreadyExists
	} else if !errors.Is(err, database.ErrNotFound) {
		return nil, mapToolSetDatabaseError(err)
	}

	source, err := s.newestToolSetView(ctx, logical)
	if err != nil {
		return nil, err
	}

	// Apply the patch to the source rendered as a draft so release intent defaults
	// to draft rather than inheriting the source's published intent.
	base := source.GetResource()
	base.Spec.Release.DesiredState = toolsetschema.ToolSetReleaseStateDraft
	base.Status.Release.State = toolsetschema.ToolSetReleaseStateDraft
	desired := base
	if patch != nil {
		if desired, err = patch.ApplyTo(base, nil); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		}
	}

	return s.createToolSetDraft(
		ctx,
		logical,
		&desired.Spec.Definition,
		desired.Spec.Release.DesiredState,
		nil, // the generation endpoint never changes the selector
	)
}

// UpdateToolSetGeneration patches one explicitly addressed generation. Only a
// draft may change; an empty patch or a primary request against an already
// published generation is a no-op so re-applying a published snapshot succeeds.
func (s *service) UpdateToolSetGeneration(
	ctx context.Context,
	id apid.ID,
	generation uint64,
	patch *toolsetschema.ToolSetPatch,
) (iface.ToolSet, error) {
	if patch == nil {
		return nil, fmt.Errorf("%w: toolset patch is required", ErrInvalidArgument)
	}
	if err := validateGenerationPatch(patch); err != nil {
		return nil, err
	}

	logical, row, err := s.loadToolSetGeneration(ctx, id, generation)
	if err != nil {
		return nil, err
	}
	view, err := s.hydrateToolSet(ctx, logical, row)
	if err != nil {
		return nil, err
	}

	hasDefinition := patch.Spec.HasDefinition()
	if row.State != toolsetschema.ToolSetReleaseStateDraft {
		requestsDraft := patch.Spec.Release != nil && patch.Spec.Release.DesiredState != nil &&
			*patch.Spec.Release.DesiredState == toolsetschema.ToolSetReleaseStateDraft
		if hasDefinition || requestsDraft {
			return nil, fmt.Errorf("%w: toolset %s generation %d is %s", ErrNotDraft, id, generation, row.State)
		}
		return view, nil
	}

	desired, err := patch.ApplyTo(view.GetResource(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	return s.writeToolSetDraft(
		ctx,
		logical,
		row,
		&desired.Spec.Definition,
		hasDefinition,
		desired.Spec.Release.DesiredState,
		nil, // selector
	)
}

// DeleteToolSet soft-deletes the logical ToolSet. Its generations become
// unreadable immediately; generated Tools are cleaned up by reconciliation.
func (s *service) DeleteToolSet(ctx context.Context, id apid.ID) error {
	return mapToolSetDatabaseError(s.db.DeleteToolSet(ctx, id))
}

// loadToolSetGeneration reads a live logical ToolSet and one of its live generations.
func (s *service) loadToolSetGeneration(
	ctx context.Context,
	id apid.ID,
	generation uint64,
) (*database.ToolSet, *database.ToolSetGeneration, error) {
	logical, err := s.db.GetToolSet(ctx, id)
	if err != nil {
		return nil, nil, mapToolSetDatabaseError(err)
	}

	row, err := s.db.GetToolSetGeneration(ctx, id, generation)
	if err != nil {
		return nil, nil, mapToolSetDatabaseError(err)
	}

	return logical, row, nil
}

// defaultToolSetView selects the generation a logical read shows: the primary,
// which new connections install, otherwise the draft, otherwise the newest.
func (s *service) defaultToolSetView(
	ctx context.Context,
	logical *database.ToolSet,
) (*ToolSet, error) {
	for _, state := range []toolsetschema.ToolSetReleaseState{
		toolsetschema.ToolSetReleaseStatePrimary,
		toolsetschema.ToolSetReleaseStateDraft,
	} {
		row, err := s.db.GetToolSetGenerationByState(ctx, logical.Id, state)
		if err == nil {
			return s.hydrateToolSet(ctx, logical, row)
		}
		if !errors.Is(err, database.ErrNotFound) {
			return nil, mapToolSetDatabaseError(err)
		}
	}

	return s.newestToolSetView(ctx, logical)
}

// newestToolSetView returns the highest-numbered live generation, the source a
// new draft is cloned from.
func (s *service) newestToolSetView(
	ctx context.Context,
	logical *database.ToolSet,
) (*ToolSet, error) {
	page := s.db.ListToolSetGenerationsBuilder().
		ForToolSetId(logical.Id).
		OrderBy(database.ToolSetGenerationOrderByGeneration, pagination.OrderByDesc).
		Limit(1).
		FetchPage(ctx)
	if page.Error != nil {
		return nil, mapToolSetDatabaseError(page.Error)
	}

	if len(page.Results) == 0 {
		return nil, ErrNotFound
	}

	return s.hydrateToolSet(ctx, logical, &page.Results[0])
}

// createToolSetDraft compiles a definition, then stores it as a new draft and
// publishes it when primary is requested, together with selector when it is
// set, in one write. A concurrently created draft returns
// ErrDraftAlreadyExists.
func (s *service) createToolSetDraft(
	ctx context.Context,
	logical *database.ToolSet,
	definition *toolsetschema.ToolSetDefinition,
	desiredState toolsetschema.ToolSetReleaseState,
	selector *toolSetSelectorChange,
) (iface.ToolSet, error) {
	publish := desiredState == toolsetschema.ToolSetReleaseStatePrimary
	encrypted, err := s.prepareToolSetDefinition(
		ctx,
		logical.Namespace,
		definition,
		publish,
	)
	if err != nil {
		return nil, err
	}

	w := database.ToolSetReleaseWrite{
		NewDraftDefinition: &encrypted,
		Publish:            publish,
	}
	selector.apply(&w)
	release, err := s.db.WriteToolSetRelease(ctx, logical.Id, w)
	if errors.Is(err, database.ErrDuplicate) {
		return nil, ErrDraftAlreadyExists
	}
	if err != nil {
		return nil, mapToolSetDatabaseError(err)
	}
	return &ToolSet{
		logical:    *release.ToolSet,
		generation: *release.Generation,
		definition: *definition,
	}, nil
}

// writeToolSetDraft replaces a draft's definition when replace is set and
// publishes it when primary is requested, together with selector when it is
// set, in one write. Publication always compiles the exact definition at the
// revision being promoted, so an unchanged draft is validated too. Stale
// selector or draft revisions return ErrToolSetConflict and change nothing.
func (s *service) writeToolSetDraft(
	ctx context.Context,
	logical *database.ToolSet,
	row *database.ToolSetGeneration,
	definition *toolsetschema.ToolSetDefinition,
	replace bool,
	desiredState toolsetschema.ToolSetReleaseState,
	selector *toolSetSelectorChange,
) (iface.ToolSet, error) {
	publish := desiredState == toolsetschema.ToolSetReleaseStatePrimary

	w := database.ToolSetReleaseWrite{
		Publish: publish,
	}

	if replace || publish {
		encrypted, err := s.prepareToolSetDefinition(
			ctx,
			logical.Namespace,
			definition,
			publish,
		)
		if err != nil {
			return nil, err
		}

		w.DraftGeneration = row.Generation
		w.DraftRevision = row.Revision
		if replace {
			w.DraftDefinition = &encrypted
		}
	}
	selector.apply(&w)

	// Nothing to write leaves the draft as it is.
	if w.DraftGeneration == 0 && w.Selector == nil {
		return &ToolSet{logical: *logical, generation: *row, definition: *definition}, nil
	}

	release, err := s.db.WriteToolSetRelease(ctx, logical.Id, w)
	if err != nil {
		return nil, mapToolSetDatabaseError(err)
	}

	if release.Generation != nil {
		row = release.Generation
	}

	return &ToolSet{
		logical:    *release.ToolSet,
		generation: *row,
		definition: *definition,
	}, nil
}

// prepareToolSetDefinition validates a generation definition, compiles every
// explicit template's executor without running authored code, and encrypts the
// serialized definition for the ToolSet's namespace. An OpenAPI draft can be
// authored before its source is acquired. Publishing it requires the operation
// compiler. MCP sources require the catalog importer.
// JavaScript initialization requires a selected helper library and is checked
// when preparing each connection's inventory, before any Tool becomes active.
func (s *service) prepareToolSetDefinition(
	ctx context.Context,
	ns string,
	definition *toolsetschema.ToolSetDefinition,
	publish bool,
) (encfield.EncryptedField, error) {
	if err := definition.Validate(nil); err != nil {
		return encfield.EncryptedField{}, fmt.Errorf("%w: spec.definition: %w", ErrInvalidArgument, err)
	}
	switch {
	case definition.Source.Explicit != nil:
		for i := range definition.Source.Explicit.Tools {
			field := fmt.Sprintf("spec.definition.source.explicit.tools[%d].spec", i)
			if err := compileToolDefinition(
				&definition.Source.Explicit.Tools[i].Spec,
				field,
			); err != nil {
				return encfield.EncryptedField{}, err
			}
		}
	case definition.Source.OpenAPI != nil:
		if publish {
			return encfield.EncryptedField{}, fmt.Errorf("%w: OpenAPI toolset publication requires operation compilation", ErrInvalidArgument)
		}
	default:
		return encfield.EncryptedField{}, fmt.Errorf("%w: MCP toolset sources are not supported yet", ErrInvalidArgument)
	}

	plaintext, err := json.Marshal(definition)
	if err != nil {
		return encfield.EncryptedField{}, fmt.Errorf("failed to serialize toolset definition: %w", err)
	}

	encrypted, err := s.encrypt.EncryptForNamespace(ctx, ns, plaintext)
	if err != nil {
		return encfield.EncryptedField{}, fmt.Errorf("failed to encrypt toolset definition: %w", err)
	}

	return encrypted, nil
}

// validateGenerationPatch validates a generation-endpoint patch and rejects
// logical changes, which belong to the logical endpoint.
// Metadata belongs to the logical ToolSet and selection is shared by all
// generations, so neither can be written through one generation.
func validateGenerationPatch(patch *toolsetschema.ToolSetPatch) error {
	if patch == nil {
		return nil
	}
	if err := patch.ValidateFor(meta.ValidationModeUpdate, nil); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	if patch.Spec != nil && patch.Spec.HasConnectionSelector() {
		return fmt.Errorf("%w: connection selection can only be changed through the logical toolset endpoint", ErrInvalidArgument)
	}
	if patch.Metadata != nil && *patch.Metadata != (meta.ObjectMetaPatch{}) {
		return fmt.Errorf("%w: metadata can only be changed through the logical toolset endpoint", ErrInvalidArgument)
	}
	return nil
}

// generationPatch keeps only a patch's generation fields, release and
// definition, so it can be re-applied to a draft after the logical record was
// updated. The input must already have passed validation.
func generationPatch(patch *toolsetschema.ToolSetPatch) *toolsetschema.ToolSetPatch {
	result := toolsetschema.NewToolSetPatch()
	result.Spec.Release = patch.Spec.Release
	result.Spec.Definition = patch.Spec.Definition
	return result
}

// defaultToolSetSelector fills an omitted selector namespace with the owner
// subtree, matching create defaults, so stored selectors are always explicit.
func defaultToolSetSelector(
	selector toolsetschema.ConnectionSelector,
	ns string,
) toolsetschema.ConnectionSelector {
	result := *selector.Clone()

	if result.Namespace == "" {
		result.Namespace = ns + namespace.WildcardSuffix
	}

	return result
}

// mapToolSetDatabaseError translates storage sentinels into core errors.
func mapToolSetDatabaseError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, database.ErrToolSetGenerationRevisionConflict),
		errors.Is(err, database.ErrToolSetSelectorRevisionConflict):
		return fmt.Errorf("%w: %w", ErrToolSetConflict, err)
	case errors.Is(err, database.ErrNamespaceDoesNotExist):
		return fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	default:
		return mapDatabaseError(err)
	}
}
