package core

import (
	"cmp"
	"slices"

	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
)

// ResourceGrant is one part of the set of resources a request may act on for a
// given resource type and verb: the resources in a namespace scope, optionally
// limited to specific ids. A request may act on a resource that any one of its
// grants covers, and an empty list of grants covers nothing.
//
// Grants already combine the actor's permissions with the request's
// restrictions, so a query can apply them as a plain OR without knowing where
// they came from.
type ResourceGrant struct {
	// NamespaceMatcher is a rendered, valid namespace matcher at or below the
	// actor's own namespace.
	NamespaceMatcher string

	// ResourceIds limits the grant to these ids. Empty means every resource in
	// the namespace scope, including one that has no id.
	ResourceIds []string
}

// GetResourceGrants returns the grants under which this request may use at
// least one of verbs on resource. It describes the same resources as Allows,
// in a form a query can filter by, and returns nil when nothing is allowed.
//
// It differs from Allows in one way. Allows treats an empty resource id as a
// check that isn't about a particular resource, and passes it for a permission
// limited to ids. Here, a grant limited to ids covers only those ids, so a
// record with no id is never covered by one.
//
// Grants made redundant by a broader one are dropped, and the order is
// deterministic.
func (ra *RequestAuth) GetResourceGrants(resource string, verbs ...string) []ResourceGrant {
	if ra == nil || !ra.IsAuthenticated() {
		return nil
	}

	var grants []ResourceGrant
	for _, verb := range verbs {
		// Actor permissions and restrictions must allow the same verb, so they
		// are intersected per verb before the verbs are combined.
		allowed := permissionGrants(ra.actor, ra.actor.Permissions, resource, verb)
		if len(ra.permissions) > 0 {
			allowed = intersectResourceGrants(
				allowed,
				permissionGrants(ra.actor, ra.permissions, resource, verb),
			)
		}
		grants = append(grants, allowed...)
	}

	return simplifyResourceGrants(grants)
}

// ConstrainResourceGrants narrows grants to the resources that matcher also
// covers, such as a namespace filter supplied by the caller. It can only
// remove access, and returns nil when nothing remains.
func ConstrainResourceGrants(grants []ResourceGrant, matcher string) []ResourceGrant {
	return simplifyResourceGrants(intersectResourceGrants(
		grants,
		[]ResourceGrant{{NamespaceMatcher: matcher}},
	))
}

// permissionGrants converts the permissions that apply to resource and verb
// into grants. A permission whose namespace can't be rendered for the actor, or
// lies outside the actor's namespace, grants nothing, as in allowsForActor.
func permissionGrants(
	actor *Actor,
	permissions []aschema.Permission,
	resource, verb string,
) []ResourceGrant {
	var grants []ResourceGrant
	for _, p := range permissions {
		if !matchesResource(p, resource) || !matchesVerb(p, verb) {
			continue
		}

		matcher, ok := constrainPermissionNamespaceToActor(actor, p.Namespace)
		if !ok {
			continue
		}

		grant := ResourceGrant{NamespaceMatcher: matcher}
		if len(p.ResourceIds) > 0 {
			// Validation rejects empty ids. Skipping any that got through must
			// not leave an empty list, which would grant every id.
			for _, id := range p.ResourceIds {
				if id != "" {
					grant.ResourceIds = append(grant.ResourceIds, id)
				}
			}
			if len(grant.ResourceIds) == 0 {
				continue
			}
		}
		grants = append(grants, grant)
	}
	return grants
}

// intersectResourceGrants returns grants covering exactly the resources
// covered by both a and b. Overlapping matchers are always nested, so each pair
// intersects to at most one grant.
func intersectResourceGrants(a, b []ResourceGrant) []ResourceGrant {
	var result []ResourceGrant
	for _, left := range a {
		for _, right := range b {
			matcher, ok := namespace.ConstrainMatcher(left.NamespaceMatcher, right.NamespaceMatcher)
			if !ok {
				continue
			}

			ids := left.ResourceIds
			switch {
			case len(left.ResourceIds) == 0:
				ids = right.ResourceIds
			case len(right.ResourceIds) > 0:
				ids = nil
				for _, id := range left.ResourceIds {
					if slices.Contains(right.ResourceIds, id) {
						ids = append(ids, id)
					}
				}
				if len(ids) == 0 {
					// No id is allowed by both. An empty list would mean all ids.
					continue
				}
			}
			result = append(result, ResourceGrant{NamespaceMatcher: matcher, ResourceIds: ids})
		}
	}
	return result
}

// simplifyResourceGrants sorts grants and their ids, and drops every grant that
// another one covers, without changing which resources are covered. It does not
// modify its input.
func simplifyResourceGrants(grants []ResourceGrant) []ResourceGrant {
	normalized := make([]ResourceGrant, 0, len(grants))
	for _, grant := range grants {
		ids := slices.Clone(grant.ResourceIds)
		slices.Sort(ids)
		normalized = append(normalized, ResourceGrant{
			NamespaceMatcher: grant.NamespaceMatcher,
			ResourceIds:      slices.Compact(ids),
		})
	}
	slices.SortFunc(normalized, func(a, b ResourceGrant) int {
		return cmp.Or(
			cmp.Compare(a.NamespaceMatcher, b.NamespaceMatcher),
			slices.Compare(a.ResourceIds, b.ResourceIds),
		)
	})

	var result []ResourceGrant
	for i, grant := range normalized {
		redundant := false
		for j, other := range normalized {
			// Two identical grants cover each other, so only the first is kept.
			if i != j && other.covers(grant) && (j < i || !grant.covers(other)) {
				redundant = true
				break
			}
		}
		if !redundant {
			result = append(result, grant)
		}
	}
	return result
}

// covers reports whether every resource other covers is also covered by g.
func (g ResourceGrant) covers(other ResourceGrant) bool {
	matcher, ok := namespace.ConstrainMatcher(g.NamespaceMatcher, other.NamespaceMatcher)
	if !ok || matcher != other.NamespaceMatcher {
		return false
	}
	if len(g.ResourceIds) == 0 {
		return true
	}
	if len(other.ResourceIds) == 0 {
		return false
	}
	for _, id := range other.ResourceIds {
		if !slices.Contains(g.ResourceIds, id) {
			return false
		}
	}
	return true
}
