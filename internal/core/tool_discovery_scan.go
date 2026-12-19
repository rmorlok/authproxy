package core

import (
	"context"
	"maps"
	"slices"
	"strings"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	authschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

// walkAuthorizedToolCandidates visits current candidate metadata in Tool ID
// order, applying exact permissions before calling visit. It continues through
// an entirely denied batch. visit can stop the walk early or return an error,
// and the caller's context governs the whole scan. Database cursors stay local
// to the walk. A caller projecting a descriptor must authorize the captured
// revision because an update can occur between the scan and that read.
func (s *service) walkAuthorizedToolCandidates(
	ctx context.Context,
	ra *authcore.RequestAuth,
	labelSelector string,
	toolSetID apid.ID,
	visit func(database.ToolCandidate) (pagination.KeepGoing, error),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ra == nil || !ra.IsAuthenticated() {
		return nil
	}

	page, err := s.db.ListToolCandidates(
		ctx,
		toolCandidateScanQuery(ra, labelSelector, toolSetID),
	)
	for err == nil {
		for _, candidate := range page.Items {
			if err := ctx.Err(); err != nil {
				return err
			}

			if !allowsAnyToolVerb(
				ra,
				candidate.Namespace,
				candidate.ConnectionId,
				candidate.Verbs,
			) {
				continue
			}

			keepGoing, err := visit(candidate)
			if err != nil {
				return err
			}

			if keepGoing == pagination.Stop {
				return ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if page.Cursor == "" {
			return nil
		}

		page, err = s.db.ListToolCandidatesFromCursor(ctx, page.Cursor)
	}

	return err
}

// toolCandidateScanQuery derives a SQL prefilter from one necessary side of
// authorization: the request restrictions when present, otherwise the actor's
// grants. This preserves the existing actor namespace constraint and templating
// without intersecting namespace patterns in the scan. The exact check still
// evaluates both sides and their connection ID restrictions for each alias.
func toolCandidateScanQuery(
	ra *authcore.RequestAuth,
	labelSelector string,
	toolSetID apid.ID,
) database.ToolCandidateQuery {
	scopeAuth := ra
	if restrictions := ra.GetPermissions(); len(restrictions) > 0 {
		actor := *ra.GetActor()
		actor.Permissions = restrictions
		scopeAuth = authcore.NewAuthenticatedRequestAuth(&actor)
	}

	verbs := make(map[string]struct{})
	for _, permission := range scopeAuth.GetActor().GetPermissions() {
		if !slices.Contains(permission.Resources, toolPermissionResource) &&
			!slices.Contains(permission.Resources, authschema.PermissionWildcard) {
			continue
		}
		for _, verb := range permission.Verbs {
			// Published Tool aliases are nonempty and have no surrounding whitespace.
			if verb != "" && strings.TrimSpace(verb) == verb {
				verbs[verb] = struct{}{}
			}
		}
	}

	query := database.ToolCandidateQuery{
		LabelSelector: labelSelector,
		ToolSetId:     toolSetID,
		Limit:         database.MaxToolCandidateLimit,
	}
	namespaces := make(map[string]struct{})
	wildcard := false
	for _, verb := range slices.Sorted(maps.Keys(verbs)) {
		scopes := scopeAuth.GetNamespacesAllowed(toolPermissionResource, verb)
		if len(scopes) == 0 {
			continue
		}

		for _, scope := range scopes {
			namespaces[scope] = struct{}{}
		}

		if verb == authschema.PermissionWildcard {
			wildcard = true
		} else {
			query.AnyVerbs = append(query.AnyVerbs, verb)
		}
	}

	query.NamespaceMatchers = slices.Sorted(maps.Keys(namespaces))
	if wildcard {
		// The database treats aliases as literals. A permission wildcard instead
		// means the SQL verb prefilter must be omitted.
		query.AnyVerbs = nil
	}
	
	return query
}
