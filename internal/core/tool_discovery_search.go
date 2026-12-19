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
) ([]rankedToolDescriptor, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: tool search context is required", ErrInvalidArgument)
	}
	query = query.WithDefaults()
	if query.Schema != api.ToolSchemaDetailNone && query.Schema != api.ToolSchemaDetailFull {
		return nil, fmt.Errorf("%w: tool search schema detail must be none or full", ErrInvalidArgument)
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
			if errors.Is(err, ErrNotFound) || errors.Is(err, ErrToolRevisionChanged) {
				// A concurrent removal, permission change, or replacement leaves no
				// result for this earlier candidate.
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			if !matchesToolSearchCapture(candidate, authorized) {
				return nil, nil
			}

			descriptor, err := s.projectToolDescriptor(ctx, authorized, query.Schema)
			if err != nil {
				return nil, err
			}

			if !query.IncludeUnavailable && descriptor.Readiness.State != api.ToolReadinessStateReady {
				return nil, nil
			}

			return descriptor, nil
		},
	)
}

// matchesToolSearchCapture verifies that searchable metadata and ownership
// still agree with the candidate used for scoring and filtering. Labels and
// keywords can change without a revision change. Skip a changed candidate so
// the result's rank and selection refer to the same capture. A fresh search
// can see the new metadata.
func matchesToolSearchCapture(candidate database.ToolCandidate, authorized *authorizedToolInvocation) bool {
	snapshot := authorized.snapshot
	return candidate.Name == snapshot.ToolName &&
		candidate.Description == authorized.definition.Description &&
		candidate.ConnectionId == snapshot.Connection.Id &&
		candidate.Namespace == snapshot.Connection.Namespace &&
		candidate.ToolSetId == snapshot.ToolSetId &&
		maps.Equal(candidate.Labels, snapshot.ToolLabels) &&
		candidate.Keywords == snapshot.ToolSearchKeywords
}
