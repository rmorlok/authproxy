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

// RefreshToolSetSource prepares a private OpenAPI snapshot outside the write
// transaction. Commit checks the generation and revision captured before I/O.
// A failure leaves the last successful draft snapshot available. Without a
// draft, a successful write clones the latest definition and attaches its
// snapshot together. The result is the addressed editable generation.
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
		// Only acquisition errors whose details are safe belong in public
		// diagnostics. Preparation can return private dependency failures.
		if errors.Is(err, openapisource.ErrAcquisitionInput) {
			return nil, invalidOpenAPIRefreshSource(err)
		}

		var fetchErr openapisource.FetchError
		if errors.As(err, &fetchErr) {
			return nil, iface.ToolSetSourceFetchError(fetchErr)
		}

		return nil, err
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
		return nil, invalidOpenAPIRefreshSource(err)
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
		return nil, invalidOpenAPIRefreshSource(err)
	}

	encrypted, digest, err := s.encryptOpenAPISourceSnapshot(
		ctx,
		view,
		normalized,
		openAPISourceSnapshotBytes,
	)
	if errors.Is(err, openapisource.ErrSnapshotLimit) {
		return nil, invalidOpenAPIRefreshSource(err)
	}
	if err != nil {
		return nil, err
	}

	write := database.ToolSetReleaseWrite{
		DraftOpenAPISnapshot: &database.ToolSetOpenAPISnapshotContent{
			EncryptedSnapshot: encrypted,
			Digest:            digest,
		},
	}

	if view.GetState() == toolsetschema.ToolSetReleaseStateDraft {
		write.DraftGeneration = view.GetGeneration()
		write.DraftRevision = view.generation.Revision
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

	return &ToolSet{
		logical:    *result.ToolSet,
		generation: *result.Generation,
		definition: view.definition,
	}, nil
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
