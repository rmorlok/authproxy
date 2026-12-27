package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/common"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
)

// The source deadline leaves time for bounded parsing, encryption, and commit.
const (
	openAPISourceRefreshTimeout  = 30 * time.Second
	openAPISourceFetchTimeout    = 20 * time.Second
	openAPISourceDocumentBytes   = 4 << 20
	openAPISourceCaptureBytes    = 16 << 20
	openAPISourceNormalizedBytes = 32 << 20
	openAPISourceSnapshotBytes   = 40 << 20 // Includes the envelope and URI metadata.
	openAPISourceMaxReferences   = 32
	openAPISourceMaxDepth        = 128
	openAPISourceMaxValues       = 250_000 // Per document.
)

// RefreshToolSetSource prepares an OpenAPI import outside the write transaction.
// The commit compares the draft definition and refresh revisions, then stores
// a snapshot or a redacted failure report. If a draft is needed, it clones the
// latest live definition in the same transaction. A recorded failure retains
// the last successful snapshot and returns the original source error.
func (s *service) RefreshToolSetSource(
	ctx context.Context,
	requestAuth *authcore.RequestAuth,
	id apid.ID,
) (iface.ToolSet, error) {
	ctx, cancel := context.WithTimeout(ctx, openAPISourceRefreshTimeout)
	defer cancel()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	logical, err := s.db.GetToolSet(ctx, id)
	if err != nil {
		return nil, mapToolSetDatabaseError(err)
	}

	// Grant checks precede hydration of the private draft or published source.
	if !requestAuth.Allows(
		logical.Namespace,
		"toolsets", // resource
		"update",   // verb
		logical.Id.String(),
	) {
		return nil, ErrNotFound
	}

	// A live draft always has the highest generation number. Without one,
	// the newest live published definition is the source for the new draft.
	view, err := s.newestToolSetView(ctx, logical)
	if err != nil {
		return nil, err
	}

	snapshot, diagnosticCode, sourceErr := s.prepareOpenAPIRefresh(
		ctx,
		requestAuth,
		view,
	)
	if sourceErr != nil && diagnosticCode == "" {
		return nil, sourceErr
	}
	
	// The fetch deadline can expire before the overall refresh deadline. Record
	// its report only while the request still has time to commit.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	write := database.ToolSetReleaseWrite{
		DraftOpenAPISnapshot: snapshot,
		DraftOpenAPIRefresh:  &database.ToolSetOpenAPIRefresh{},
	}
	if sourceErr != nil {
		// Only preparation paths with redacted errors supply a diagnostic code.
		write.DraftOpenAPIRefresh.Diagnostics = []toolsetschema.SourceDiagnostic{{
			Severity: toolsetschema.SourceDiagnosticSeverityError,
			Code:     diagnosticCode,
			Message:  sourceErr.Error(),
		}}
	}

	if view.GetState() == toolsetschema.ToolSetReleaseStateDraft {
		write.DraftGeneration = view.GetGeneration()
		write.DraftRevision = view.generation.Revision
		write.DraftOpenAPIRefresh.ExpectedRevision = view.generation.OpenAPIRefreshRevision
	} else {
		write.CloneLatestDraft = &database.ToolSetGenerationVersion{
			Generation: view.GetGeneration(),
			Revision:   view.generation.Revision,
		}
	}

	result, err := s.db.WriteToolSetRelease(ctx, id, write)
	if err != nil {
		return nil, mapToolSetDatabaseError(err)
	}
	if sourceErr != nil {
		return nil, sourceErr
	}

	return &ToolSet{
		logical:    *result.ToolSet,
		generation: *result.Generation,
		definition: view.definition,
	}, nil
}

// prepareOpenAPIRefresh captures and validates the source for an authorized
// ToolSet. A nonempty diagnostic code marks redacted source errors. The caller
// checks the request context before persisting them. Authorization and private
// dependency failures return an empty code.
func (s *service) prepareOpenAPIRefresh(
	ctx context.Context,
	requestAuth *authcore.RequestAuth,
	view *ToolSet,
) (snapshot *database.ToolSetOpenAPISnapshotContent, diagnosticCode string, err error) {
	acquired, err := s.acquireOpenAPIToolSetSource(
		ctx,
		requestAuth,
		view,
		openapisource.Limits{
			MaxDocumentBytes: openAPISourceDocumentBytes,
			MaxTotalBytes:    openAPISourceCaptureBytes,
			MaxReferences:    openAPISourceMaxReferences,
			Timeout:          openAPISourceFetchTimeout,
		},
	)
	if err != nil {
		var fetchErr openapisource.FetchError
		switch {
		case errors.Is(err, openapisource.ErrAcquisitionInput):
			return nil, "invalid-source", invalidOpenAPIRefreshSource(err)
		case errors.Is(err, openapisource.ErrFetchTimeout):
			return nil, "source-fetch-timeout", err
		case errors.As(err, &fetchErr):
			return nil, "source-fetch-failed", iface.ToolSetSourceFetchError(fetchErr)
		default:
			return nil, "", err
		}
	}

	normalized, err := openapisource.Normalize(
		ctx,
		acquired,
		openapisource.NormalizationLimits{
			MaxInputBytes:  openAPISourceCaptureBytes,
			MaxOutputBytes: openAPISourceNormalizedBytes,
			MaxDepth:       openAPISourceMaxDepth,
			MaxValues:      openAPISourceMaxValues,
		},
	)
	if err != nil {
		return nil, "invalid-document", invalidOpenAPIRefreshSource(err)
	}

	// Check captured identities and the effective document bases offline.
	// Operation compilation selects and validates the references it uses.
	if _, err := openapisource.NewReferenceResolver(
		ctx,
		normalized,
		openapisource.ReferenceLimits{
			MaxDocuments: openAPISourceMaxReferences + 1,
			JSON: common.JSONDecodeLimits{
				MaxBytes:  openAPISourceNormalizedBytes,
				MaxDepth:  openAPISourceMaxDepth,
				MaxValues: openAPISourceMaxValues,
			},
		},
	); err != nil {
		return nil, "invalid-references", invalidOpenAPIRefreshSource(err)
	}

	encrypted, digest, err := s.encryptOpenAPISourceSnapshot(
		ctx,
		view,
		normalized,
		openAPISourceSnapshotBytes,
	)
	if errors.Is(err, openapisource.ErrSnapshotLimit) {
		return nil, "snapshot-too-large", invalidOpenAPIRefreshSource(err)
	}
	if err != nil {
		return nil, "", err
	}

	return &database.ToolSetOpenAPISnapshotContent{
		EncryptedSnapshot: encrypted,
		Digest:            digest,
	}, "", nil
}

// invalidOpenAPIRefreshSource exposes the already redacted errors from
// source validation, normalization, identity validation, and byte-limit checks
// as client errors.
func invalidOpenAPIRefreshSource(err error) error {
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	return fmt.Errorf("%w: %w", ErrInvalidArgument, err)
}
