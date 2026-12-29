package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
)

// ToolSetReleaseWrite describes a set of ToolSet writes that must commit
// together: an optional selector replacement, an optional new or edited draft,
// optional source refresh results, and an optional publication. Committing
// them in one transaction means a membership pass sees a consistent selector
// and primary. The caller validates, compiles, and encrypts the definition and
// prepares source refresh results.
type ToolSetReleaseWrite struct {
	// Selector, when set, replaces the connection selector. The write fails
	// with ErrToolSetSelectorRevisionConflict, changing nothing, unless the
	// stored selector revision still equals ExpectedSelectorRevision. Even an
	// identical replacement advances the revision to invalidate stale membership work.
	Selector                 *toolsetschema.ConnectionSelector
	ExpectedSelectorRevision uint64

	// NewDraftDefinition, when set, creates a revision-one draft with this
	// definition, as CreateToolSetGeneration does. It cannot be combined with
	// CloneLatestDraft or DraftGeneration.
	NewDraftDefinition *encfield.EncryptedField

	// CloneLatestDraft creates a revision-one draft using the latest live
	// generation's definition. It conflicts if that generation or revision
	// changed since preparation, or if a draft already exists.
	CloneLatestDraft *ToolSetGenerationVersion

	// DraftGeneration and DraftRevision address an existing draft to edit or
	// publish. The write conflicts unless that draft is still at DraftRevision.
	DraftGeneration uint64
	DraftRevision   uint64

	// DraftDefinition, when set with DraftGeneration, replaces the addressed
	// draft's definition, as UpdateToolSetGenerationDraft does.
	DraftDefinition *encfield.EncryptedField

	// DraftOpenAPISnapshot attaches a prepared snapshot to a created or
	// addressed draft. A changed snapshot on an otherwise unchanged draft
	// advances its revision so older preparation and publication work conflicts.
	DraftOpenAPISnapshot *ToolSetOpenAPISnapshotContent

	// DraftOpenAPIRefresh records the outcome of an attempt against a created
	// or addressed draft. A successful attempt supplies a snapshot and can
	// clear previous diagnostics in the same transaction.
	DraftOpenAPIRefresh *ToolSetOpenAPIRefresh

	// Publish promotes the created or addressed draft to primary, demoting the
	// previous primary, as PublishToolSetGeneration does.
	Publish bool
}

// ToolSetGenerationVersion identifies the live definition read before a
// release write prepared a new draft.
type ToolSetGenerationVersion struct {
	Generation uint64
	Revision   uint64
}

// ToolSetReleaseResult is the state a ToolSetReleaseWrite committed.
type ToolSetReleaseResult struct {
	// ToolSet is the logical record after the write.
	ToolSet *ToolSet

	// Generation is the generation addressed by a draft, refresh or publication
	// write. It is nil when the write only replaces the selector.
	Generation *ToolSetGeneration

	// OpenAPISnapshot is the associated snapshot when the write supplied one.
	// An equal digest at the same revision returns the existing snapshot.
	OpenAPISnapshot *ToolSetOpenAPISnapshot
}

// validate checks the write's shape before any transaction opens.
func (w *ToolSetReleaseWrite) validate(id apid.ID) error {
	if err := validateToolSetID(id); err != nil {
		return err
	}
	if w.Selector != nil {
		if err := validateToolSetSelectorRevision(w.ExpectedSelectorRevision); err != nil {
			return err
		}
	}
	createsDraft := w.NewDraftDefinition != nil || w.CloneLatestDraft != nil
	if createsDraft && w.DraftGeneration != 0 {
		return errors.New("a toolset release write cannot both create and address a draft")
	}
	if w.NewDraftDefinition != nil && w.NewDraftDefinition.IsZero() {
		return errors.New("encrypted toolset definition is required")
	}
	if clone := w.CloneLatestDraft; clone != nil {
		if w.NewDraftDefinition != nil {
			return errors.New("a toolset release write cannot both supply and clone a new draft definition")
		}
		if err := validateToolSetGenerationAddress(id, clone.Generation); err != nil {
			return err
		}
		if err := validateToolSetGenerationRevision(clone.Revision); err != nil {
			return err
		}
	}
	if w.DraftGeneration != 0 {
		if err := validateToolSetGenerationAddress(id, w.DraftGeneration); err != nil {
			return err
		}
		if err := validateToolSetGenerationRevision(w.DraftRevision); err != nil {
			return err
		}
	}
	if w.DraftDefinition != nil {
		if w.DraftGeneration == 0 {
			return errors.New("a replacement draft definition requires a draft generation")
		}
		if w.DraftDefinition.IsZero() {
			return errors.New("encrypted toolset definition is required")
		}
	}
	if w.DraftOpenAPISnapshot != nil {
		if !createsDraft && w.DraftGeneration == 0 {
			return errors.New("an OpenAPI source snapshot requires a created or addressed draft")
		}
		if err := w.DraftOpenAPISnapshot.validate(); err != nil {
			return err
		}
	}
	if w.DraftOpenAPIRefresh != nil {
		if !createsDraft && w.DraftGeneration == 0 {
			return errors.New("an OpenAPI refresh outcome requires a created or addressed draft")
		}
		if err := w.DraftOpenAPIRefresh.validate(w.DraftOpenAPISnapshot != nil); err != nil {
			return err
		}
	}
	if w.Publish && !createsDraft && w.DraftGeneration == 0 {
		return errors.New("publishing requires a created or addressed draft")
	}
	if w.Selector == nil && !createsDraft && w.DraftDefinition == nil &&
		w.DraftOpenAPISnapshot == nil && w.DraftOpenAPIRefresh == nil && !w.Publish {
		return errors.New("a toolset release write must change something")
	}
	return nil
}

// WriteToolSetRelease applies w to the live ToolSet id in one transaction and
// records one ToolSet change for any committed updates. Selector, definition,
// and snapshot changes record Spec. Publication and visible diagnostic changes
// record State. A stale selector, draft revision, refresh revision, or clone
// source rolls back every part.
func (s *service) WriteToolSetRelease(
	ctx context.Context,
	id apid.ID,
	w ToolSetReleaseWrite,
) (*ToolSetReleaseResult, error) {
	if err := w.validate(id); err != nil {
		return nil, err
	}

	result := &ToolSetReleaseResult{}
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		// Lock the parent before reading even for selector-only writes. A
		// concurrent SQLite writer can otherwise leave us with a stale snapshot
		// that cannot be upgraded to a write transaction.
		if _, err := s.lockToolSetForGenerationWrite(ctx, tx, id); err != nil {
			return err
		}
		logical, err := s.getToolSet(ctx, tx, sq.Eq{"id": id})
		if err != nil {
			return err
		}

		var aspects ResourceChangeAspects
		if w.Selector != nil {
			if logical, err = s.replaceToolSetSelectorTx(
				ctx,
				tx,
				logical,
				w.ExpectedSelectorRevision,
				*w.Selector,
			); err != nil {
				return err
			}
			aspects |= ResourceChangeAspectSpec
		}

		newDraftDefinition := w.NewDraftDefinition
		if w.CloneLatestDraft != nil {
			definition, err := s.loadToolSetDraftCloneDefinition(ctx, tx, id, *w.CloneLatestDraft)
			if err != nil {
				return err
			}
			newDraftDefinition = &definition
		}

		generation, revision := w.DraftGeneration, w.DraftRevision
		switch {
		case newDraftDefinition != nil:
			if result.Generation, err = s.insertToolSetDraftTx(
				ctx,
				tx,
				id,
				*newDraftDefinition,
			); err != nil {
				return err
			}
			generation, revision = result.Generation.Generation, result.Generation.Revision
			aspects |= ResourceChangeAspectSpec
		case w.DraftDefinition != nil:
			var clearedDiagnostics bool
			if result.Generation, clearedDiagnostics, err = s.replaceToolSetDraftTx(
				ctx,
				tx,
				id,
				generation,
				revision,
				*w.DraftDefinition,
			); err != nil {
				return err
			}
			revision = result.Generation.Revision
			aspects |= ResourceChangeAspectSpec
			if clearedDiagnostics {
				aspects |= ResourceChangeAspectState
			}
		}

		if w.DraftOpenAPISnapshot != nil || w.DraftOpenAPIRefresh != nil {
			// Draft creation or replacement already established an unobserved
			// revision in this transaction. Only a snapshot-only draft write
			// needs to advance the existing revision here.
			advanceRevision := result.Generation == nil
			if advanceRevision {
				result.Generation, err = s.getToolSetGeneration(
					ctx,
					tx,
					sq.Eq{
						"g.tool_set_id": id,
						"g.generation":  generation,
					},
				)
				if err != nil {
					return err
				}
			}

			if result.Generation.State != toolsetschema.ToolSetReleaseStateDraft ||
				result.Generation.Revision != revision {
				return ErrToolSetGenerationRevisionConflict
			}
			if refresh := w.DraftOpenAPIRefresh; refresh != nil &&
				result.Generation.OpenAPIRefreshRevision != refresh.ExpectedRevision {
				return ErrToolSetGenerationRevisionConflict
			}

			if w.DraftOpenAPISnapshot != nil {
				var changed bool
				result.OpenAPISnapshot, changed, err = s.storeToolSetDraftOpenAPISnapshotTx(
					ctx,
					tx,
					result.Generation,
					*w.DraftOpenAPISnapshot,
					advanceRevision,
				)
				if err != nil {
					return err
				}
				revision = result.Generation.Revision
				if changed {
					aspects |= ResourceChangeAspectSpec
				}
			}

			if w.DraftOpenAPIRefresh != nil {
				changed, err := s.storeToolSetDraftOpenAPIRefreshTx(ctx, tx, result.Generation, *w.DraftOpenAPIRefresh)
				if err != nil {
					return err
				}
				if changed {
					aspects |= ResourceChangeAspectState
				}
			}
		}

		if w.Publish {
			if result.Generation, err = s.publishToolSetDraftTx(
				ctx,
				tx,
				id,
				generation,
				revision,
			); err != nil {
				return err
			}
			aspects |= ResourceChangeAspectState
		}

		result.ToolSet = logical
		if aspects == 0 {
			return nil // An unchanged snapshot and report do not publish an event.
		}

		return changes.recordChange(
			ResourceChangeKindToolSet,
			id,
			logical.Namespace,
			aspects,
		)
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// loadToolSetDraftCloneDefinition checks that the source generation is still
// the newest live generation, even if a competing draft was created and then
// published before this write. The caller must hold the ToolSet parent lock.
// Use the current ciphertext because key rotation preserves the revision.
func (s *service) loadToolSetDraftCloneDefinition(
	ctx context.Context,
	tx *sql.Tx,
	id apid.ID,
	expected ToolSetGenerationVersion,
) (encfield.EncryptedField, error) {
	var version ToolSetGenerationVersion
	var state toolsetschema.ToolSetReleaseState
	var definition encfield.EncryptedField
	err := s.sq.
		Select("generation", "revision", "state", "encrypted_definition").
		From(ToolSetGenerationsTable).
		Where(sq.Eq{"tool_set_id": id, "deleted_at": nil}).
		OrderBy("generation DESC").
		Limit(1).
		Suffix(s.optionalRowLockClause(rowLockForNoKeyUpdate)).
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(&version.Generation, &version.Revision, &state, &definition)
	if errors.Is(err, sql.ErrNoRows) {
		return encfield.EncryptedField{}, ErrToolSetGenerationRevisionConflict
	}
	if err != nil {
		return encfield.EncryptedField{}, err
	}
	if version != expected || state == toolsetschema.ToolSetReleaseStateDraft {
		return encfield.EncryptedField{}, ErrToolSetGenerationRevisionConflict
	}
	return definition, nil
}

// validateToolSetSelectorRevision rejects an expected selector revision that
// can never match or can no longer advance.
func validateToolSetSelectorRevision(revision uint64) error {
	if revision == 0 || revision >= math.MaxInt64 {
		return errors.New("expected selector revision must be positive and allow a signed 64-bit increment")
	}
	return nil
}

// replaceToolSetSelectorTx replaces existing's connection selector within tx
// when its selector revision still equals expectedRevision, advancing the
// revision even for an identical policy. The caller must lock the ToolSet
// before reading existing within tx and record the Spec change on success.
func (s *service) replaceToolSetSelectorTx(
	ctx context.Context,
	tx *sql.Tx,
	existing *ToolSet,
	expectedRevision uint64,
	selector toolsetschema.ConnectionSelector,
) (*ToolSet, error) {
	if existing.SelectorRevision != expectedRevision {
		return nil, ErrToolSetSelectorRevisionConflict
	}
	if err := selector.ValidateForNamespace(
		existing.Namespace,
		nil, // validation context
	); err != nil {
		return nil, fmt.Errorf("invalid toolset connection selector: %w", err)
	}

	// Enforce the expected revision on the write as well as the locked read.
	var result ToolSet
	err := s.sq.
		Update(ToolSetsTable).
		Set("connection_selector", toolSetSelectorDB(selector)).
		Set("selector_revision", sq.Expr("selector_revision + 1")).
		Set("updated_at", apctx.GetClock(ctx).Now()).
		Where(sq.Eq{
			"id":                existing.Id,
			"selector_revision": expectedRevision,
			"deleted_at":        nil,
		}).
		Suffix("RETURNING " + strings.Join(result.cols(), ", ")).
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(result.fields()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrToolSetSelectorRevisionConflict
	}
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// insertToolSetDraftTx creates a revision-one draft under the ToolSet id within
// tx, allocating the next number across all historical rows, including
// tombstones. An existing live draft returns ErrDuplicate. The caller must hold
// lockToolSetForGenerationWrite and records the change.
func (s *service) insertToolSetDraftTx(
	ctx context.Context,
	tx *sql.Tx,
	id apid.ID,
	definition encfield.EncryptedField,
) (*ToolSetGeneration, error) {
	now := apctx.GetNowMicrosecond(ctx)
	result := ToolSetGeneration{
		ToolSetId:           id,
		Generation:          1,
		State:               toolsetschema.ToolSetReleaseStateDraft,
		EncryptedDefinition: definition,
		Revision:            1,
		CreatedAt:           now,
		UpdatedAt:           now,
		EncryptedAt:         &now,
	}
	if err := result.Validate(); err != nil {
		return nil, err
	}

	var previous uint64
	err := s.sq.
		Select("COALESCE(MAX(generation), 0)").
		From(ToolSetGenerationsTable).
		Where(sq.Eq{"tool_set_id": id}).
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(&previous)
	if err != nil {
		return nil, err
	}
	if previous >= math.MaxInt64 {
		return nil, errors.New("toolset generation number exhausted")
	}
	result.Generation = previous + 1

	_, err = s.sq.
		Insert(ToolSetGenerationsTable).
		Columns(result.cols()...).
		Values(result.values()...).
		RunWith(tx).
		ExecContext(ctx)
	if err != nil {
		return nil, wrapDatabaseMutationError("failed to create toolset generation", err)
	}
	return &result, nil
}

// replaceToolSetDraftTx replaces the definition of the draft at generation
// within tx, only if it is still at expectedRevision, and advances its
// revision. It also clears diagnostics for the previous definition and reports
// whether that cleared a visible report. A published or stale draft returns
// ErrToolSetGenerationRevisionConflict. The caller holds the ToolSet parent
// lock and records Spec and any State change.
func (s *service) replaceToolSetDraftTx(
	ctx context.Context,
	tx *sql.Tx,
	id apid.ID,
	generation uint64,
	expectedRevision uint64,
	definition encfield.EncryptedField,
) (*ToolSetGeneration, bool, error) {
	current, err := s.getToolSetGeneration(ctx, tx, sq.Eq{
		"g.tool_set_id": id,
		"g.generation":  generation,
	})
	if err != nil {
		return nil, false, err
	}
	if current.State != toolsetschema.ToolSetReleaseStateDraft ||
		current.Revision != expectedRevision ||
		expectedRevision == math.MaxInt64 {
		return nil, false, ErrToolSetGenerationRevisionConflict
	}

	now := apctx.GetClock(ctx).Now()
	var result ToolSetGeneration
	err = s.sq.
		Update(ToolSetGenerationsTable).
		Set("encrypted_definition", definition).
		Set("openapi_import_diagnostics", nil).
		Set("revision", sq.Expr("revision + 1")).
		Set("updated_at", now).
		Set("encrypted_at", now).
		Where(sq.Eq{
			"tool_set_id": id,
			"generation":  generation,
			"state":       toolsetschema.ToolSetReleaseStateDraft,
			"revision":    expectedRevision,
			"deleted_at":  nil,
		}).
		Suffix("RETURNING " + strings.Join(result.cols(), ", ")).
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(result.fields()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrToolSetGenerationRevisionConflict
	}
	if err != nil {
		return nil, false, fmt.Errorf("failed to update toolset draft: %w", err)
	}
	return &result, len(current.ImportDiagnostics) > 0, nil
}

// publishToolSetDraftTx promotes the draft at generation to primary within tx,
// only if it is still at expectedRevision, and demotes the previous primary to
// active. A published or stale draft returns
// ErrToolSetGenerationRevisionConflict. The caller must hold
// lockToolSetForGenerationWrite and records the change.
func (s *service) publishToolSetDraftTx(
	ctx context.Context,
	tx *sql.Tx,
	id apid.ID,
	generation uint64,
	expectedRevision uint64,
) (*ToolSetGeneration, error) {
	current, err := s.getToolSetGeneration(ctx, tx, sq.Eq{
		"g.tool_set_id": id,
		"g.generation":  generation,
	})
	if err != nil {
		return nil, err
	}
	if current.State != toolsetschema.ToolSetReleaseStateDraft ||
		current.Revision != expectedRevision {
		return nil, ErrToolSetGenerationRevisionConflict
	}

	// Release the unique primary slot before promoting the draft. Rollback
	// restores the former primary if promotion or commit fails.
	now := apctx.GetClock(ctx).Now()
	_, err = s.sq.
		Update(ToolSetGenerationsTable).
		Set("state", toolsetschema.ToolSetReleaseStateActive).
		Set("updated_at", now).
		Where(sq.Eq{
			"tool_set_id": id,
			"state":       toolsetschema.ToolSetReleaseStatePrimary,
			"deleted_at":  nil,
		}).
		RunWith(tx).
		ExecContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to demote previous toolset primary: %w", err)
	}

	var result ToolSetGeneration
	err = s.sq.
		Update(ToolSetGenerationsTable).
		Set("state", toolsetschema.ToolSetReleaseStatePrimary).
		Set("updated_at", now).
		Where(sq.Eq{
			"tool_set_id": id,
			"generation":  generation,
			"state":       toolsetschema.ToolSetReleaseStateDraft,
			"revision":    expectedRevision,
			"deleted_at":  nil,
		}).
		Suffix("RETURNING " + strings.Join(result.cols(), ", ")).
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(result.fields()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrToolSetGenerationRevisionConflict
	}
	if err != nil {
		return nil, fmt.Errorf("failed to publish toolset generation: %w", err)
	}
	return &result, nil
}
