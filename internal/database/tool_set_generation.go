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
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/util"
)

// ToolSetGenerationsTable stores generation-owned definitions and release state.
const ToolSetGenerationsTable = "tool_set_generations"

// ErrToolSetGenerationRevisionConflict means a concurrent change invalidated
// the observed draft or refresh revision. Callers must reload and validate
// before retrying.
var ErrToolSetGenerationRevisionConflict = errors.New("toolset generation is no longer the expected draft revision")

// ToolSetGeneration is an encrypted definition owned by a logical ToolSet.
// Its composite identity is retained after soft deletion, so generation numbers
// cannot be reused. Published plaintext is immutable; key rotation may replace
// its ciphertext without changing the definition revision or release state.
type ToolSetGeneration struct {
	ToolSetId           apid.ID
	Generation          uint64
	State               toolsetschema.ToolSetReleaseState
	EncryptedDefinition encfield.EncryptedField

	// Revision starts at one and advances on every accepted draft replacement.
	// Publication compares the revision the caller validated. It is independent
	// of the logical ToolSet's selector revision and of encryption-key rotation.
	Revision    uint64
	CreatedAt   time.Time
	UpdatedAt   time.Time
	EncryptedAt *time.Time
	DeletedAt   *time.Time

	// OpenAPIRefreshRevision advances on each recorded refresh outcome. Zero
	// means no refresh outcome has been recorded for this generation.
	OpenAPIRefreshRevision uint64
	// ImportDiagnostics is the redacted report from the last recorded outcome.
	// A successful refresh or definition replacement clears the report.
	ImportDiagnostics []toolsetschema.SourceDiagnostic
}

func init() {
	RegisterEncryptedField(EncryptedFieldRegistration{
		Table:            ToolSetGenerationsTable,
		PrimaryKeyCols:   []string{"tool_set_id", "generation"},
		EncryptedCols:    []string{"encrypted_definition"},
		JoinTable:        ToolSetsTable,
		JoinLocalCol:     "tool_set_id",
		JoinRemoteCol:    "id",
		JoinNamespaceCol: "namespace",
	})
}

// cols lists columns in migration order, matching fields and values.
func (g *ToolSetGeneration) cols() []string {
	return []string{
		"tool_set_id",
		"generation",
		"state",
		"encrypted_definition",
		"revision",
		"created_at",
		"updated_at",
		"encrypted_at",
		"deleted_at",
		"openapi_refresh_revision",
		"openapi_import_diagnostics",
	}
}

// fields supplies destinations for scanning one encrypted generation.
func (g *ToolSetGeneration) fields() []any {
	return []any{
		&g.ToolSetId,
		&g.Generation,
		&g.State,
		&g.EncryptedDefinition,
		&g.Revision,
		&g.CreatedAt,
		&g.UpdatedAt,
		&g.EncryptedAt,
		&g.DeletedAt,
		&g.OpenAPIRefreshRevision,
		(*toolSetImportDiagnostics)(&g.ImportDiagnostics),
	}
}

// values supplies insertion values using the canonical encrypted-field codec.
func (g *ToolSetGeneration) values() []any {
	return []any{
		g.ToolSetId,
		g.Generation,
		g.State,
		g.EncryptedDefinition,
		g.Revision,
		g.CreatedAt,
		g.UpdatedAt,
		g.EncryptedAt,
		g.DeletedAt,
		g.OpenAPIRefreshRevision,
		toolSetImportDiagnostics(g.ImportDiagnostics),
	}
}

// toolSetImportDiagnostics adds SQL encoding to the canonical diagnostic list.
// SQL NULL represents an empty report.
type toolSetImportDiagnostics []toolsetschema.SourceDiagnostic

// Value stores the report as JSON text on both providers. The text column
// preserves escapes such as \u0000 in exact source keys and JSON Pointers.
func (d toolSetImportDiagnostics) Value() (driver.Value, error) {
	if len(d) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(d)
	return string(data), err
}

// Scan decodes either provider's JSON representation into a detached list.
// A failed decode leaves the receiver unchanged. SQL NULL clears it.
func (d *toolSetImportDiagnostics) Scan(src any) error {
	if src == nil {
		*d = nil
		return nil
	}
	var data []byte
	switch value := src.(type) {
	case string:
		data = []byte(value)
	case []byte:
		data = value
	default:
		return fmt.Errorf("toolSetImportDiagnostics: cannot scan %T", src)
	}
	var diagnostics toolSetImportDiagnostics
	if err := json.Unmarshal(data, &diagnostics); err != nil {
		return err
	}
	*d = diagnostics
	return nil
}

// Validate checks storage identity, counters, release state, and the presence of
// encrypted content. Decryption and definition/compiler validation belong to the
// calling service, including source readiness checks before publication.
func (g *ToolSetGeneration) Validate() error {
	if g == nil {
		return errors.New("toolset generation is required")
	}

	if err := validateToolSetGenerationAddress(g.ToolSetId, g.Generation); err != nil {
		return err
	}

	if err := validateToolSetGenerationRevision(g.Revision); err != nil {
		return err
	}
	if g.OpenAPIRefreshRevision > math.MaxInt64 {
		return errors.New("toolset OpenAPI refresh revision must fit in a signed 64-bit integer")
	}

	switch g.State {
	case toolsetschema.ToolSetReleaseStateDraft,
		toolsetschema.ToolSetReleaseStatePrimary,
		toolsetschema.ToolSetReleaseStateActive,
		toolsetschema.ToolSetReleaseStateArchived:
	default:
		return errors.New("invalid toolset generation state")
	}

	if g.EncryptedDefinition.IsZero() {
		return errors.New("encrypted toolset definition is required")
	}

	return nil
}

// validateToolSetGenerationAddress rejects identities outside the shared SQL
// integer range before they reach a database driver.
func validateToolSetGenerationAddress(id apid.ID, generation uint64) error {
	if err := validateToolSetID(id); err != nil {
		return err
	}

	if generation == 0 || generation > math.MaxInt64 {
		return errors.New("toolset generation must be a positive signed 64-bit integer")
	}

	return nil
}

// validateToolSetGenerationRevision rejects missing or unrepresentable revisions.
func validateToolSetGenerationRevision(revision uint64) error {
	if revision == 0 || revision > math.MaxInt64 {
		return errors.New("toolset generation revision must be a positive signed 64-bit integer")
	}

	return nil
}

// lockToolSetForGenerationWrite takes a metadata-neutral write lock on a live
// parent before reading any generations. This serializes allocation, draft edits,
// publication, and parent deletion on PostgreSQL and SQLite without a deferred
// SQLite read transaction needing to upgrade its snapshot to a write lock.
// The caller owns the transaction and must commit or roll it back. It returns
// the ToolSet's namespace, so callers can record the ToolSet's change.
func (s *service) lockToolSetForGenerationWrite(
	ctx context.Context,
	tx *sql.Tx,
	id apid.ID,
) (string, error) {
	var namespace string
	err := s.sq.
		Update(ToolSetsTable).
		Set("id", id).
		Where(sq.Eq{
			"id":         id,
			"deleted_at": nil,
		}).
		Suffix("RETURNING namespace").
		RunWith(tx).
		QueryRowContext(ctx).
		Scan(&namespace)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}

	return namespace, nil
}

// CreateToolSetGeneration creates a revision-one draft under a live ToolSet.
// It allocates the next number across all historical rows, including tombstones.
// An existing live draft returns ErrDuplicate; definitions are never upserted.
func (s *service) CreateToolSetGeneration(
	ctx context.Context,
	id apid.ID,
	definition encfield.EncryptedField,
) (*ToolSetGeneration, error) {
	var result *ToolSetGeneration
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		toolSetNamespace, err := s.lockToolSetForGenerationWrite(ctx, tx, id)
		if err != nil {
			return err
		}
		if result, err = s.insertToolSetDraftTx(ctx, tx, id, definition); err != nil {
			return err
		}

		// A new draft generation is a change to the ToolSet's definition.
		return changes.recordChange(ResourceChangeKindToolSet, id, toolSetNamespace, ResourceChangeAspectSpec)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// getToolSetGeneration reads one generation through a supplied runner. Conditions
// use the g alias; both the generation and its logical parent must be live.
func (s *service) getToolSetGeneration(
	ctx context.Context,
	runner sq.BaseRunner,
	where sq.Eq,
) (*ToolSetGeneration, error) {
	var result ToolSetGeneration

	columns := util.PrependStringToAll("g.", result.cols())
	err := s.sq.
		Select(columns...).
		From(ToolSetGenerationsTable + " g").
		Join(ToolSetsTable + " t ON t.id = g.tool_set_id").
		Where(where).
		Where(sq.Eq{
			"g.deleted_at": nil,
			"t.deleted_at": nil,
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

// GetToolSetGeneration returns a live generation by its composite identity.
func (s *service) GetToolSetGeneration(
	ctx context.Context,
	id apid.ID,
	generation uint64,
) (*ToolSetGeneration, error) {
	if err := validateToolSetGenerationAddress(id, generation); err != nil {
		return nil, err
	}

	return s.getToolSetGeneration(ctx, s.db, sq.Eq{"g.tool_set_id": id, "g.generation": generation})
}

// GetToolSetGenerationByState finds the sole draft or primary of a live ToolSet.
// Other states are rejected because multiple historical generations can share them.
func (s *service) GetToolSetGenerationByState(
	ctx context.Context,
	id apid.ID,
	state toolsetschema.ToolSetReleaseState,
) (*ToolSetGeneration, error) {
	if err := validateToolSetID(id); err != nil {
		return nil, err
	}

	if state != toolsetschema.ToolSetReleaseStateDraft &&
		state != toolsetschema.ToolSetReleaseStatePrimary {
		return nil, errors.New("toolset generation lookup requires draft or primary state")
	}

	return s.getToolSetGeneration(ctx, s.db, sq.Eq{"g.tool_set_id": id, "g.state": state})
}

// UpdateToolSetGenerationDraft replaces only the observed editable revision.
// Every accepted replacement advances Revision, even for identical content.
// Published definitions cannot be edited; stale or exhausted revisions conflict.
func (s *service) UpdateToolSetGenerationDraft(
	ctx context.Context,
	id apid.ID,
	generation uint64,
	expectedRevision uint64,
	definition encfield.EncryptedField,
) (*ToolSetGeneration, error) {
	if err := validateToolSetGenerationAddress(id, generation); err != nil {
		return nil, err
	}

	if err := validateToolSetGenerationRevision(expectedRevision); err != nil {
		return nil, err
	}

	if definition.IsZero() {
		return nil, errors.New("encrypted toolset definition is required")
	}

	var result *ToolSetGeneration
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		toolSetNamespace, err := s.lockToolSetForGenerationWrite(ctx, tx, id)
		if err != nil {
			return err
		}
		var diagnosticsCleared bool
		if result, diagnosticsCleared, err = s.replaceToolSetDraftTx(ctx, tx, id, generation, expectedRevision, definition); err != nil {
			return err
		}

		// Report both the new definition and any clearing of the old report.
		aspects := ResourceChangeAspectSpec
		if diagnosticsCleared {
			aspects |= ResourceChangeAspectState
		}
		return changes.recordChange(ResourceChangeKindToolSet, id, toolSetNamespace, aspects)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// PublishToolSetGeneration promotes exactly the draft revision validated by the
// caller and demotes the previous primary to active in the same transaction.
// Definition/source validation must finish before this call; it performs no
// decryption or compilation. Publication leaves content revisions, ciphertext,
// selector policy, and existing connection bindings unchanged.
func (s *service) PublishToolSetGeneration(
	ctx context.Context,
	id apid.ID,
	generation uint64,
	expectedRevision uint64,
) (*ToolSetGeneration, error) {
	if err := validateToolSetGenerationAddress(id, generation); err != nil {
		return nil, err
	}

	if err := validateToolSetGenerationRevision(expectedRevision); err != nil {
		return nil, err
	}

	var result *ToolSetGeneration
	err := s.transactionWithResourceChanges(ctx, func(tx *sql.Tx, changes *resourceChangeRecorder) error {
		toolSetNamespace, err := s.lockToolSetForGenerationWrite(ctx, tx, id)
		if err != nil {
			return err
		}
		if result, err = s.publishToolSetDraftTx(ctx, tx, id, generation, expectedRevision); err != nil {
			return err
		}

		// Publishing changes which generation is primary, as a connector
		// generation's state change does for its connector.
		return changes.recordChange(ResourceChangeKindToolSet, id, toolSetNamespace, ResourceChangeAspectState)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
