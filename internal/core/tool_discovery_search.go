package core

import (
	"context"
	"errors"
	"fmt"
	"maps"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/api"
)

// searchToolDescriptorBatch returns a bounded batch of authorized usage
// descriptors, including one lookahead result for continuation. It uses the
// query's default schema detail and limit and returns only ready Tools unless
// IncludeUnavailable is true. The private position is meaningful within the
// same query and caller scope; a public cursor must authenticate that scope.
func (s *service) searchToolDescriptorBatch(
	ctx context.Context,
	ra *authcore.RequestAuth,
	query api.ToolSearchQuery,
	after *toolSearchPosition,
) (rankedToolBatch, error) {
	if ctx == nil {
		return rankedToolBatch{}, fmt.Errorf("%w: tool search context is required", ErrInvalidArgument)
	}
	query = query.WithDefaults()

	orderField, _, err := query.ResolveOrderBy()
	if err != nil {
		return rankedToolBatch{}, fmt.Errorf("%w: %s", ErrInvalidArgument, err)
	}

	return s.rankToolCandidates(
		ctx,
		ra,
		query,
		*query.Limit+1,
		after,
		func(candidate database.ToolCandidate) (*api.ToolDescriptor, error) {
			authorized, err := s.authorizeToolInvocation(
				ctx,
				ra,
				candidate.Id,
				&candidate.ActiveRevision,
			)
			if err != nil {
				return nil, s.handleToolSearchCandidateError(ctx, candidate, err)
			}
			if !matchesToolSearchCapture(candidate, authorized, orderField) {
				return nil, nil
			}

			descriptor, err := s.projectToolDescriptor(ctx, authorized, query.Schema)
			if err != nil {
				return nil, s.handleToolSearchCandidateError(ctx, candidate, err)
			}

			if !query.IncludeUnavailable && descriptor.Readiness.State != api.ToolReadinessStateReady {
				return nil, nil
			}

			return descriptor, nil
		},
	)
}

// handleToolSearchCandidateError returns nil when a single candidate should be
// skipped. Context and storage failures still stop the search so callers do
// not receive an apparently complete page after an interrupted scan.
func (s *service) handleToolSearchCandidateError(ctx context.Context, candidate database.ToolCandidate, err error) error {
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, errToolDefinitionLoad) {
		// A definition error may contain sensitive source data. Log only the
		// affected Tool identity and revision for administrative investigation.
		s.logger.WarnContext(
			ctx,
			"skipping tool during search because its definition or connector definition could not be loaded",
			"tool_id", candidate.Id.String(),
			"revision", candidate.ActiveRevision,
		)
		return nil
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrToolRevisionChanged) {
		// A concurrent removal, permission change, or replacement leaves no
		// result for this earlier candidate.
		return nil
	}
	return err
}

// matchesToolSearchCapture verifies that searchable metadata and ownership
// still agree with the candidate used for scoring and filtering. Labels and
// keywords can change without a revision change. Skip a changed candidate so
// the result's rank and selection refer to the same capture. A fresh search
// can see the new metadata.
func matchesToolSearchCapture(
	candidate database.ToolCandidate,
	authorized *authorizedToolInvocation,
	orderField api.ToolSearchOrderByField,
) bool {
	snapshot := authorized.snapshot

	// An updated Tool must not be projected at a stale timestamp position.
	switch orderField {
	case api.ToolSearchOrderByCreatedAt:
		if !candidate.CreatedAt.Equal(snapshot.ToolCreatedAt) {
			return false
		}
	case api.ToolSearchOrderByUpdatedAt:
		if !candidate.UpdatedAt.Equal(snapshot.ToolUpdatedAt) {
			return false
		}
	}
	
	return candidate.Name == snapshot.ToolName &&
		candidate.Description == authorized.definition.Description &&
		candidate.ConnectionId == snapshot.Connection.Id &&
		candidate.Namespace == snapshot.Connection.Namespace &&
		candidate.ToolSetId == snapshot.ToolSetId &&
		maps.Equal(candidate.Labels, snapshot.ToolLabels) &&
		candidate.Keywords == snapshot.ToolSearchKeywords
}
