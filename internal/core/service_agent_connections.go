package core

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

const agentConnectionCursorPurpose = "agent-connections:v2"
const maxAgentConnectionCursorBytes = 4096

var errInvalidAgentConnectionCursor = fmt.Errorf("%w: invalid agent connection continuation", ErrInvalidArgument)
var errStaleAgentConnectionCursor = fmt.Errorf("%w: agent connection continuation is stale; restart the list", ErrStaleContinuation)

// agentConnectionCursor binds a continuation to the caller, original page size,
// authorization scope, and authorized catalog. AfterID is the last emitted
// connection ID.
type agentConnectionCursor struct {
	Purpose            string  `json:"purpose"`
	ActorID            apid.ID `json:"actorId"`
	ScopeFingerprint   string  `json:"scopeFingerprint"`
	CatalogFingerprint string  `json:"catalogFingerprint"`
	Limit              int     `json:"limit"`
	AfterID            apid.ID `json:"afterId"`
}

// agentConnectionEvidence represents one authorized reason for exposing a
// connection. ToolID is empty for an independent raw proxy grant. Hashing
// evidence in scan order avoids retaining the entire authorized inventory.
type agentConnectionEvidence struct {
	Summary api.AgentConnectionSummary
	ToolID  apid.ID
}

// ListAgentConnections returns one ID-ordered page of minimal connection
// identities visible through a current Tool grant or an independent proxy
// grant. It includes unavailable connections, and CanProxy reports permission
// rather than readiness. Continuations reauthorize the same catalog on each
// request and reject changes to the caller, page size, or visible evidence.
func (s *service) ListAgentConnections(
	ctx context.Context,
	ra *authcore.RequestAuth,
	query api.AgentConnectionListQuery,
) (*api.AgentConnectionList, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: agent connection context is required", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ra == nil || !ra.IsAuthenticated() {
		return nil, ErrNotFound
	}
	if err := query.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidArgument, err)
	}

	requestedLimit := query.Limit

	permissionFingerprint, err := ra.PermissionFingerprint()
	if err != nil {
		return nil, err
	}

	bindings := agentConnectionCursor{
		Purpose:          agentConnectionCursorPurpose,
		ActorID:          ra.MustGetActor().GetId(),
		ScopeFingerprint: permissionFingerprint,
	}

	var prior *agentConnectionCursor
	var limit int
	var savedLimit int
	if query.Continue != "" {
		prior, err = s.parseAgentConnectionCursor(ctx, query.Continue, bindings)
		if err != nil {
			return nil, err
		}

		bindings.AfterID = prior.AfterID
		savedLimit = prior.Limit
		if requestedLimit != nil {
			limit = *requestedLimit
		} else {
			limit = prior.Limit
		}
	} else {
		query = query.WithDefaults()
		limit = *query.Limit
		savedLimit = limit
	}
	bindings.Limit = savedLimit

	// Keep only the next page and a single lookahead. Hash all permitted
	// evidence, including summaries before the cursor and outside the window,
	// so those changes also invalidate an outstanding continuation.
	items := make([]api.AgentConnectionSummary, 0, limit+1)
	catalog := sha256.New()
	encoder := json.NewEncoder(catalog)
	err = s.walkAgentConnectionEvidence(ctx, ra, func(evidence agentConnectionEvidence) error {
		if err := encoder.Encode(evidence); err != nil {
			return err
		}

		id := evidence.Summary.ID
		if id <= bindings.AfterID.String() {
			return nil
		}

		index, found := slices.BinarySearchFunc(
			items,
			id,
			func(item api.AgentConnectionSummary, id string) int {
				return cmp.Compare(item.ID, id)
			},
		)
		if found || index == limit+1 {
			return nil
		}
		if len(items) == limit+1 {
			items = items[:limit]
		}

		items = slices.Insert(items, index, evidence.Summary)

		return nil
	})
	if err != nil {
		return nil, err
	}

	bindings.CatalogFingerprint = hex.EncodeToString(catalog.Sum(nil))

	if prior != nil && prior.CatalogFingerprint != bindings.CatalogFingerprint {
		return nil, errStaleAgentConnectionCursor
	}

	var continuation string
	if len(items) > limit {
		items = items[:limit]
		bindings.AfterID = apid.ID(items[limit-1].ID)
		continuation, err = pagination.MakeCursor(ctx, s.encrypt, bindings)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	result := api.NewAgentConnectionList(items, continuation)

	return &result, nil
}

// walkAgentConnectionEvidence visits only exactly authorized reasons for
// connection visibility. The proxy scan covers connections with no Tools.
// The Tool scan reuses the invocation authorization capture and requires no
// connector hydration, readiness evaluation, or upstream requests.
func (s *service) walkAgentConnectionEvidence(
	ctx context.Context,
	ra *authcore.RequestAuth,
	visit func(agentConnectionEvidence) error,
) error {
	// Explicit proxy grants are evaluated independently of Tool permissions.
	// An empty scope must not reach the list builder, where it means all namespaces.
	if scopes := ra.GetNamespacesAllowed(toolPermissionResource, "proxy"); len(scopes) > 0 {
		err := s.db.ListConnectionsBuilder().
			ForNamespaceMatchers(scopes).
			Limit(database.MaxToolCandidateLimit).
			Enumerate(ctx, func(page pagination.PageResult[database.Connection]) (pagination.KeepGoing, error) {
				for _, connection := range page.Results {
					if err := ctx.Err(); err != nil {
						return pagination.Stop, err
					}

					if connection.Id.IsNil() {
						continue
					}

					summary := agentConnectionSummary(ra, connection)
					if !summary.CanProxy {
						continue
					}

					if err := visit(agentConnectionEvidence{Summary: summary}); err != nil {
						return pagination.Stop, err
					}
				}

				return pagination.Continue, ctx.Err()
			})
		if err != nil {
			return err
		}
	}

	return s.walkAuthorizedToolCandidates(
		ctx,
		ra,
		"", // labelSelector
		apid.Nil,
		func(candidate database.ToolCandidate) (pagination.KeepGoing, error) {
			authorized, err := s.authorizeToolInvocation(ctx, ra, candidate.Id, &candidate.ActiveRevision)
			if err != nil {
				return pagination.Continue, s.handleToolSearchCandidateError(ctx, candidate, err)
			}

			return pagination.Continue, visit(agentConnectionEvidence{
				Summary: agentConnectionSummary(ra, authorized.snapshot.Connection),
				ToolID:  authorized.snapshot.Revision.ToolId,
			})
		},
	)
}

// agentConnectionSummary exposes only identity and the effective proxy grant.
// Callers have already established that the connection itself is visible.
func agentConnectionSummary(
	ra *authcore.RequestAuth,
	connection database.Connection,
) api.AgentConnectionSummary {
	return api.NewAgentConnectionSummary(
		api.ToolConnectionIdentity{
			ID:   connection.Id.String(),
			Name: string(connection.Name),
		},
		ra.Allows(
			connection.Namespace,
			toolPermissionResource,
			"proxy",
			connection.Id.String(),
		),
	)
}

// parseAgentConnectionCursor rejects invalid or foreign continuations before
// scanning the catalog. A legitimate token is still subject to current ACLs.
func (s *service) parseAgentConnectionCursor(
	ctx context.Context,
	token string,
	bindings agentConnectionCursor,
) (*agentConnectionCursor, error) {
	if len(token) > maxAgentConnectionCursorBytes {
		return nil, errInvalidAgentConnectionCursor
	}

	parsed, err := pagination.ParseCursor[agentConnectionCursor](ctx, s.encrypt, token)
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, contextErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}

	if err != nil ||
		parsed.Purpose != bindings.Purpose ||
		parsed.ActorID != bindings.ActorID ||
		parsed.Limit < 1 ||
		parsed.Limit > api.MaxAgentConnectionListLimit ||
		parsed.AfterID.IsNil() ||
		parsed.AfterID.ValidatePrefix(apid.PrefixConnection) != nil {
		return nil, errInvalidAgentConnectionCursor
	}

	if digest, err := hex.DecodeString(parsed.CatalogFingerprint); err != nil || len(digest) != sha256.Size {
		return nil, errInvalidAgentConnectionCursor
	}

	if parsed.ScopeFingerprint != bindings.ScopeFingerprint {
		return nil, errStaleAgentConnectionCursor
	}

	return parsed, nil
}
