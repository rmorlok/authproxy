package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"reflect"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
)

// ToolSetOpenAPIRefresh is a prepared OpenAPI refresh outcome. Its revision
// fences concurrent attempts even when the winning snapshot is unchanged.
// The caller produces redacted diagnostics for the generation's status.
type ToolSetOpenAPIRefresh struct {
	// ExpectedRevision is the draft's observed OpenAPIRefreshRevision, or zero
	// when the same write creates the draft.
	ExpectedRevision uint64

	// Diagnostics replaces the previous report. A successful refresh can
	// supply an empty report to clear previous failures.
	Diagnostics []toolsetschema.SourceDiagnostic
}

// validate checks the outcome shape before a release transaction opens.
func (r ToolSetOpenAPIRefresh) validate(hasSnapshot bool) error {
	if r.ExpectedRevision >= math.MaxInt64 {
		return errors.New("OpenAPI refresh revision has no successor in the signed 64-bit range")
	}
	if !hasSnapshot && len(r.Diagnostics) == 0 {
		return errors.New("an OpenAPI refresh outcome requires a source snapshot or diagnostics")
	}
	for i, diagnostic := range r.Diagnostics {
		if err := diagnostic.Validate(nil); err != nil {
			return fmt.Errorf("invalid OpenAPI import diagnostic %d: %w", i, err)
		}
	}
	return nil
}

// storeToolSetDraftOpenAPIRefreshTx records an attempt on the addressed draft
// under its parent lock. Only a visible report change updates UpdatedAt. The
// private refresh revision advances on every accepted attempt, independently
// of the definition revision and last successful snapshot.
func (s *service) storeToolSetDraftOpenAPIRefreshTx(
	ctx context.Context,
	tx *sql.Tx,
	draft *ToolSetGeneration,
	refresh ToolSetOpenAPIRefresh,
) (bool, error) {
	diagnostics := refresh.Diagnostics
	if len(diagnostics) == 0 {
		diagnostics = nil // The stored representation of an empty report is NULL.
	}
	changed := !reflect.DeepEqual(draft.ImportDiagnostics, diagnostics)

	update := s.sq.Update(ToolSetGenerationsTable).
		Set("openapi_refresh_revision", sq.Expr("openapi_refresh_revision + 1")).
		Where(sq.Eq{
			"tool_set_id":              draft.ToolSetId,
			"generation":               draft.Generation,
			"revision":                 draft.Revision,
			"openapi_refresh_revision": refresh.ExpectedRevision,
			"state":                    toolsetschema.ToolSetReleaseStateDraft,
			"deleted_at":               nil,
		})
	if changed {
		update = update.Set("openapi_import_diagnostics", toolSetImportDiagnostics(diagnostics)).
			Set("updated_at", apctx.GetNowMicrosecond(ctx))
	}

	err := update.Suffix("RETURNING openapi_refresh_revision, openapi_import_diagnostics, updated_at").
		RunWith(tx).QueryRowContext(ctx).Scan(
		&draft.OpenAPIRefreshRevision,
		(*toolSetImportDiagnostics)(&draft.ImportDiagnostics),
		&draft.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrToolSetGenerationRevisionConflict
	}
	if err != nil {
		return false, fmt.Errorf("failed to store toolset OpenAPI refresh outcome: %w", err)
	}
	return changed, nil
}
