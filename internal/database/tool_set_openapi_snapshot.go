package database

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/util"
)

// ToolSetOpenAPISnapshotsTable stores the private source snapshot for each
// generation separately from its routinely loaded definition.
const ToolSetOpenAPISnapshotsTable = "tool_set_openapi_snapshots"

// ToolSetOpenAPISnapshotContent is the prepared snapshot that a caller can
// install on a draft. The digest identifies the plaintext before namespace
// encryption, so key rotation does not change source identity.
type ToolSetOpenAPISnapshotContent struct {
	EncryptedSnapshot encfield.EncryptedField
	Digest            string
}

// validate checks the ciphertext envelope and lowercase SHA-256 digest shape.
// The caller owns encryption and ensures the digest matches the plaintext.
func (c ToolSetOpenAPISnapshotContent) validate() error {
	if c.EncryptedSnapshot.ID.IsNil() || c.EncryptedSnapshot.Data == "" {
		return errors.New("encrypted OpenAPI source snapshot is required")
	}
	if len(c.Digest) != 64 || strings.ToLower(c.Digest) != c.Digest {
		return errors.New("OpenAPI source snapshot digest must be lowercase SHA-256 hex")
	}
	if _, err := hex.DecodeString(c.Digest); err != nil {
		return errors.New("OpenAPI source snapshot digest must be lowercase SHA-256 hex")
	}
	return nil
}

// ToolSetOpenAPISnapshot is the last stored source for one generation.
// GenerationRevision identifies the generation revision the snapshot was
// attached to. A draft definition edit may leave the previous successful
// snapshot readable at an earlier revision.
type ToolSetOpenAPISnapshot struct {
	ToolSetId          apid.ID
	Generation         uint64
	GenerationRevision uint64
	ToolSetOpenAPISnapshotContent
	CreatedAt   time.Time
	UpdatedAt   time.Time
	EncryptedAt *time.Time
	DeletedAt   *time.Time
}

func init() {
	RegisterEncryptedField(EncryptedFieldRegistration{
		Table:            ToolSetOpenAPISnapshotsTable,
		PrimaryKeyCols:   []string{"tool_set_id", "generation"},
		EncryptedCols:    []string{"encrypted_snapshot"},
		JoinTable:        ToolSetsTable,
		JoinLocalCol:     "tool_set_id",
		JoinRemoteCol:    "id",
		JoinNamespaceCol: "namespace",
	})
}

// cols lists snapshot columns in migration order, matching fields and values.
func (r *ToolSetOpenAPISnapshot) cols() []string {
	return []string{
		"tool_set_id",
		"generation",
		"generation_revision",
		"encrypted_snapshot",
		"digest",
		"created_at",
		"updated_at",
		"encrypted_at",
		"deleted_at",
	}
}

// fields supplies scan destinations for one encrypted snapshot.
func (r *ToolSetOpenAPISnapshot) fields() []any {
	return []any{
		&r.ToolSetId,
		&r.Generation,
		&r.GenerationRevision,
		&r.EncryptedSnapshot,
		&r.Digest,
		&r.CreatedAt,
		&r.UpdatedAt,
		&r.EncryptedAt,
		&r.DeletedAt,
	}
}

// values supplies snapshot insertion values in column order.
func (r *ToolSetOpenAPISnapshot) values() []any {
	return []any{
		r.ToolSetId,
		r.Generation,
		r.GenerationRevision,
		r.EncryptedSnapshot,
		r.Digest,
		r.CreatedAt,
		r.UpdatedAt,
		r.EncryptedAt,
		r.DeletedAt,
	}
}

// GetToolSetOpenAPISnapshot returns the last stored source for a live
// generation. Callers that require a current draft snapshot must match its
// GenerationRevision to the generation revision they captured.
func (s *service) GetToolSetOpenAPISnapshot(
	ctx context.Context,
	id apid.ID,
	generation uint64,
) (*ToolSetOpenAPISnapshot, error) {
	if err := validateToolSetGenerationAddress(id, generation); err != nil {
		return nil, err
	}
	return s.getToolSetOpenAPISnapshot(ctx, s.db, id, generation)
}

// getToolSetOpenAPISnapshot reads a snapshot through runner. Its generation
// and logical ToolSet must both be live.
func (s *service) getToolSetOpenAPISnapshot(
	ctx context.Context,
	runner sq.BaseRunner,
	id apid.ID,
	generation uint64,
) (*ToolSetOpenAPISnapshot, error) {
	var result ToolSetOpenAPISnapshot
	err := s.sq.
		Select(util.PrependStringToAll("a.", result.cols())...).
		From(ToolSetOpenAPISnapshotsTable + " a").
		Join(ToolSetGenerationsTable + " g ON g.tool_set_id = a.tool_set_id AND g.generation = a.generation").
		Join(ToolSetsTable + " t ON t.id = a.tool_set_id").
		Where(sq.Eq{
			"a.tool_set_id": id,
			"a.generation":  generation,
			"a.deleted_at":  nil,
			"g.deleted_at":  nil,
			"t.deleted_at":  nil,
		}).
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

// storeToolSetDraftOpenAPISnapshotTx attaches content to the locked, validated
// draft. It reports whether the attachment changed. When advanceRevision is
// true, the snapshot is the only change to the draft, so this advances the
// draft's revision and updates the supplied draft with the new metadata. A
// draft created or edited in this transaction already has a fresh revision.
func (s *service) storeToolSetDraftOpenAPISnapshotTx(
	ctx context.Context,
	tx *sql.Tx,
	draft *ToolSetGeneration,
	content ToolSetOpenAPISnapshotContent,
	advanceRevision bool,
) (*ToolSetOpenAPISnapshot, bool, error) {
	if draft.State != toolsetschema.ToolSetReleaseStateDraft ||
		draft.DeletedAt != nil {
		return nil, false, ErrToolSetGenerationRevisionConflict
	}

	current, err := s.getToolSetOpenAPISnapshot(ctx, tx, draft.ToolSetId, draft.Generation)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}

	if current != nil &&
		current.Digest == content.Digest &&
		current.GenerationRevision == draft.Revision {
		return current, false, nil
	}

	now := apctx.GetNowMicrosecond(ctx)
	revision, generationUpdatedAt := draft.Revision, draft.UpdatedAt
	if advanceRevision {
		if draft.Revision == math.MaxInt64 {
			return nil, false, ErrToolSetGenerationRevisionConflict
		}

		err = s.sq.
			Update(ToolSetGenerationsTable).
			Set("revision", sq.Expr("revision + 1")).
			Set("updated_at", now).
			Where(sq.Eq{
				"tool_set_id": draft.ToolSetId,
				"generation":  draft.Generation,
				"revision":    draft.Revision,
				"state":       toolsetschema.ToolSetReleaseStateDraft,
				"deleted_at":  nil,
			}).
			Suffix("RETURNING revision, updated_at").
			RunWith(tx).
			QueryRowContext(ctx).
			Scan(&revision, &generationUpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrToolSetGenerationRevisionConflict
		}
		if err != nil {
			return nil, false, fmt.Errorf("failed to advance toolset draft revision: %w", err)
		}
	}

	var result ToolSetOpenAPISnapshot
	returning := "RETURNING " + strings.Join(result.cols(), ", ")
	if current == nil {
		row := ToolSetOpenAPISnapshot{
			ToolSetId:                     draft.ToolSetId,
			Generation:                    draft.Generation,
			GenerationRevision:            revision,
			ToolSetOpenAPISnapshotContent: content,
			CreatedAt:                     now,
			UpdatedAt:                     now,
			EncryptedAt:                   &now,
		}
		err = s.sq.
			Insert(ToolSetOpenAPISnapshotsTable).
			Columns(row.cols()...).
			Values(row.values()...).
			Suffix(returning).
			RunWith(tx).
			QueryRowContext(ctx).
			Scan(result.fields()...)
	} else {
		update := s.sq.Update(ToolSetOpenAPISnapshotsTable).
			Set("generation_revision", revision).
			Set("updated_at", now).
			Where(sq.Eq{
				"tool_set_id":         draft.ToolSetId,
				"generation":          draft.Generation,
				"generation_revision": current.GenerationRevision,
				"deleted_at":          nil,
			})
		if current.Digest != content.Digest {
			update = update.Set("digest", content.Digest).
				Set("encrypted_snapshot", content.EncryptedSnapshot).
				Set("encrypted_at", now)
		}

		// Reattaching unchanged content keeps the stored ciphertext, including
		// any key rotation that happened since it was read.
		err = update.Suffix(returning).RunWith(tx).QueryRowContext(ctx).Scan(result.fields()...)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrToolSetGenerationRevisionConflict
	}
	if err != nil {
		return nil, false, wrapDatabaseMutationError("failed to store toolset OpenAPI snapshot", err)
	}

	draft.Revision, draft.UpdatedAt = revision, generationUpdatedAt

	return &result, true, nil
}
