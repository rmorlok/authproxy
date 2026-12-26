package core

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

const (
	// A versioned purpose distinguishes discovery tokens from other resource cursors.
	toolSearchCursorPurpose = "tool-search:v3"
	// The cursor contains only fixed-size digests, original limit, and a rank position.
	maxToolSearchCursorBytes = 4096
)

// errInvalidToolSearchCursor represents malformed, foreign, or query-mismatched tokens.
var errInvalidToolSearchCursor = fmt.Errorf("%w: invalid tool search continuation", ErrInvalidArgument)

// errStaleToolSearchCursor represents an authentic token for the same caller
// and query whose authorization scope or matching catalog has since changed.
var errStaleToolSearchCursor = fmt.Errorf("%w: tool search continuation is stale; restart the search", ErrStaleContinuation)

// toolSearchCursor is the encrypted continuation state. The rank position
// identifies the last emitted descriptor rather than the lookahead result.
type toolSearchCursor struct {
	Purpose            string     `json:"purpose"`
	ActorID            apid.ID    `json:"actorId"`
	ScopeFingerprint   string     `json:"scopeFingerprint"`
	QueryFingerprint   string     `json:"queryFingerprint"`
	CatalogFingerprint string     `json:"catalogFingerprint"`
	Limit              int        `json:"limit"`
	AfterID            apid.ID    `json:"afterId"`
	AfterScore         int        `json:"afterScore"`
	AfterTimestamp     *time.Time `json:"afterTimestamp,omitempty"`
}

// SearchTools returns a page of authorized usage descriptors in the requested
// order. The caller repeats the query when supplying a continuation. A cursor
// can resume only the same principal, grants, query and matching catalog;
// each scan reauthorizes candidates and captures current descriptor readiness.
func (s *service) SearchTools(
	ctx context.Context,
	ra *authcore.RequestAuth,
	query api.ToolSearchQuery,
) (*api.ToolDescriptorList, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: tool search context is required", ErrInvalidArgument)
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

	terms, err := toolSearchTerms(query.Query)
	if err != nil {
		return nil, err
	}

	if _, err := database.ParseLabelSelector(query.LabelSelector); err != nil {
		return nil, fmt.Errorf("%w: invalid tool label selector: %v", ErrInvalidArgument, err)
	}

	requestedLimit := query.Limit
	query = query.WithDefaults()

	orderField, _, err := query.ResolveOrderBy()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidArgument, err)
	}

	token := query.Continue
	query.Continue = ""

	permissionFingerprint, err := ra.PermissionFingerprint()
	if err != nil {
		return nil, err
	}

	// Exclude Limit from QueryFingerprint so callers can override limit per page
	// or omit it to fall back to the original page size stored in the token.
	fingerprintQuery := query
	fingerprintQuery.Limit = nil
	queryData, err := json.Marshal(fingerprintQuery)
	if err != nil {
		return nil, err
	}

	bindings := toolSearchCursor{
		Purpose:          toolSearchCursorPurpose,
		ActorID:          ra.MustGetActor().GetId(),
		ScopeFingerprint: permissionFingerprint,
		QueryFingerprint: sha256Hex(queryData),
	}

	var after *toolSearchPosition
	var prior *toolSearchCursor
	var limit int
	var savedLimit int
	if token != "" {
		if len(terms) == 0 && strings.TrimSpace(query.Query) != "" {
			return nil, errInvalidToolSearchCursor
		}

		prior, err = s.parseToolSearchCursor(
			ctx,
			token,
			bindings,
			len(terms),
			orderField,
		)
		if err != nil {
			return nil, err
		}

		savedLimit = prior.Limit
		if requestedLimit != nil {
			limit = *requestedLimit
		} else {
			limit = prior.Limit
		}
		query.Limit = &limit

		after = &toolSearchPosition{
			score: prior.AfterScore,
			id:    prior.AfterID,
		}

		if prior.AfterTimestamp != nil {
			after.timestamp = *prior.AfterTimestamp
		}
	} else {
		limit = *query.Limit
		savedLimit = limit
	}
	bindings.Limit = savedLimit

	batch, err := s.searchToolDescriptorBatch(ctx, ra, query, after)
	if err != nil {
		return nil, err
	}

	if prior != nil && prior.CatalogFingerprint != batch.catalogFingerprint {
		return nil, errStaleToolSearchCursor
	}

	var continuation string
	if len(batch.items) > limit {
		last := batch.items[limit-1].position
		bindings.CatalogFingerprint = batch.catalogFingerprint
		bindings.AfterID, bindings.AfterScore = last.id, last.score

		if orderField == api.ToolSearchOrderByCreatedAt ||
			orderField == api.ToolSearchOrderByUpdatedAt {
			bindings.AfterTimestamp = &last.timestamp
		}

		continuation, err = pagination.MakeCursor(ctx, s.encrypt, bindings)
		if err != nil {
			return nil, err
		}

		batch.items = batch.items[:limit]
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	items := make([]api.ToolDescriptor, 0, len(batch.items))
	for _, item := range batch.items {
		items = append(items, *item.descriptor)
	}

	result := api.NewToolDescriptorList(items, continuation)

	return &result, nil
}

// parseToolSearchCursor checks the encrypted token's domain, scope, query, and
// position before executing database reads. Malformed and mismatched tokens
// share one public error, including tokens from other resource list endpoints.
func (s *service) parseToolSearchCursor(
	ctx context.Context,
	token string,
	bindings toolSearchCursor,
	termCount int,
	orderField api.ToolSearchOrderByField,
) (*toolSearchCursor, error) {
	if len(token) > maxToolSearchCursorBytes {
		return nil, errInvalidToolSearchCursor
	}

	parsed, err := pagination.ParseCursor[toolSearchCursor](ctx, s.encrypt, token)
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, contextErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	if err != nil ||
		parsed.Purpose != bindings.Purpose ||
		parsed.ActorID != bindings.ActorID ||
		parsed.QueryFingerprint != bindings.QueryFingerprint ||
		parsed.Limit < 1 ||
		parsed.Limit > api.MaxToolSearchLimit ||
		parsed.AfterID.IsNil() ||
		parsed.AfterID.ValidatePrefix(apid.PrefixTool) != nil ||
		parsed.AfterScore < termCount ||
		parsed.AfterScore > termCount*maxToolSearchTermScore {
		return nil, errInvalidToolSearchCursor
	}

	if digest, err := hex.DecodeString(parsed.CatalogFingerprint); err != nil || len(digest) != 32 {
		return nil, errInvalidToolSearchCursor
	}
	switch orderField {
	case api.ToolSearchOrderByCreatedAt,
		api.ToolSearchOrderByUpdatedAt:
		if parsed.AfterTimestamp == nil {
			return nil, errInvalidToolSearchCursor
		}
	default:
		if parsed.AfterTimestamp != nil {
			return nil, errInvalidToolSearchCursor
		}
	}

	if parsed.ScopeFingerprint != bindings.ScopeFingerprint {
		return nil, errStaleToolSearchCursor
	}

	return parsed, nil
}
