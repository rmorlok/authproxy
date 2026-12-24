package core

import (
	"testing"

	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/stretchr/testify/require"
)

// eventPermission allows listing resource-events in ns, optionally limited to
// ids.
func eventPermission(ns string, ids ...string) aschema.Permission {
	return aschema.Permission{
		Namespace:   ns,
		Resources:   []string{"resource-events"},
		ResourceIds: ids,
		Verbs:       []string{"list"},
	}
}

func TestGetResourceGrants(t *testing.T) {
	tests := []struct {
		name         string
		permissions  []aschema.Permission
		restrictions []aschema.Permission
		expected     []ResourceGrant
	}{
		{
			name: "permissions for other resources or verbs grant nothing",
			permissions: []aschema.Permission{
				{
					Namespace: "root.**",
					Resources: []string{"connections"},
					Verbs:     []string{"list"}},
				{
					Namespace: "root.**",
					Resources: []string{"resource-events"},
					Verbs:     []string{"get"}, // should be list
				},
			},
		},
		{
			name:        "wildcard resources and verbs apply",
			permissions: aschema.AllPermissions(),
			expected: []ResourceGrant{
				{
					NamespaceMatcher: "root.**",
				},
			},
		},
		{
			name: "ids are sorted and deduplicated",
			permissions: []aschema.Permission{
				eventPermission("root.a", "cxn_2", "cxn_1", "cxn_2"),
			},
			expected: []ResourceGrant{
				{
					NamespaceMatcher: "root.a",
					ResourceIds:      []string{"cxn_1", "cxn_2"},
				},
			},
		},
		{
			name: "grants inside a broader one are dropped",
			permissions: []aschema.Permission{
				eventPermission("root.a.b"),
				eventPermission("root.a.**"),
				eventPermission("root.a", "cxn_1"),
				eventPermission("root.a.**"),
			},
			expected: []ResourceGrant{
				{
					NamespaceMatcher: "root.a.**",
				},
			},
		},
		{
			name: "ids granted separately on one matcher are merged",
			permissions: []aschema.Permission{
				eventPermission("root.a", "cxn_2"),
				eventPermission("root.a", "cxn_1"),
				eventPermission("root.a.**", "cxn_1"),
			},
			expected: []ResourceGrant{
				{
					NamespaceMatcher: "root.a",
					ResourceIds:      []string{"cxn_1", "cxn_2"},
				},
				{
					NamespaceMatcher: "root.a.**",
					ResourceIds:      []string{"cxn_1"},
				},
			},
		},
		{
			name: "an unlimited grant absorbs ids on the same matcher",
			permissions: []aschema.Permission{
				eventPermission("root.a", "cxn_1"),
				eventPermission("root.a"),
			},
			expected: []ResourceGrant{
				{
					NamespaceMatcher: "root.a",
				},
			},
		},
		{
			name: "a wider namespace limited to ids does not absorb an unlimited one",
			permissions: []aschema.Permission{
				eventPermission("root.**", "cxn_1"),
				eventPermission("root.a"),
			},
			expected: []ResourceGrant{
				{
					NamespaceMatcher: "root.**",
					ResourceIds:      []string{"cxn_1"},
				},
				{
					NamespaceMatcher: "root.a",
				},
			},
		},
		{
			name: "a restriction narrows the namespace and the ids",
			permissions: []aschema.Permission{
				eventPermission("root.a.**", "cxn_1", "cxn_2"),
			},
			restrictions: []aschema.Permission{
				eventPermission("root.a.b", "cxn_2", "cxn_3"),
			},
			expected: []ResourceGrant{
				{
					NamespaceMatcher: "root.a.b",
					ResourceIds:      []string{"cxn_2"},
				},
			},
		},
		{
			name: "disjoint ids grant nothing rather than every id",
			permissions: []aschema.Permission{
				eventPermission("root.a", "cxn_1"),
			},
			restrictions: []aschema.Permission{
				eventPermission("root.a", "cxn_2"),
			},
		},
		{
			name:        "a restriction for another resource grants nothing",
			permissions: aschema.AllPermissions(),
			restrictions: []aschema.Permission{
				{
					Namespace: "root.**",
					Resources: []string{"connections"},
					Verbs:     []string{"list"},
				},
			},
		},
		{
			name: "templated namespaces render, and unrenderable ones grant nothing",
			permissions: []aschema.Permission{
				eventPermission("root.{{labels.team}}"),
				eventPermission("root.{{labels.missing}}.**"),
			},
			expected: []ResourceGrant{
				{
					NamespaceMatcher: "root.a",
				},
			},
		},
		{
			name: "an invalid empty id does not widen the grant",
			permissions: []aschema.Permission{
				eventPermission("root.a", ""),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ra := &RequestAuth{
				actor:       &Actor{Namespace: "root", Labels: map[string]string{"team": "a"}, Permissions: tt.permissions},
				permissions: tt.restrictions,
			}
			require.Equal(t, tt.expected, ra.GetResourceGrants("resource-events", "list"))
		})
	}

	t.Run("unauthenticated requests have no grants", func(t *testing.T) {
		require.Nil(t, NewUnauthenticatedRequestAuth().GetResourceGrants("resource-events", "list"))
		require.Nil(t, (*RequestAuth)(nil).GetResourceGrants("resource-events", "list"))
	})

	t.Run("permissions outside the actor's namespace grant nothing", func(t *testing.T) {
		// A stored permission above the actor is cut down to its own subtree.
		ra := &RequestAuth{actor: &Actor{Namespace: "root.a", Permissions: []aschema.Permission{eventPermission("root.**"), eventPermission("root.b")}}}
		require.Equal(t, []ResourceGrant{{NamespaceMatcher: "root.a.**"}}, ra.GetResourceGrants("resource-events", "list"))
	})

	t.Run("verbs are combined, but each must pass both permission sets", func(t *testing.T) {
		get := func(ns string) aschema.Permission {
			p := eventPermission(ns)
			p.Verbs = []string{"get"}
			return p
		}

		// Either verb is enough, so both namespaces are covered.
		ra := &RequestAuth{actor: &Actor{Namespace: "root", Permissions: []aschema.Permission{eventPermission("root.a"), get("root.b")}}}
		require.Equal(t, []ResourceGrant{{NamespaceMatcher: "root.a"}, {NamespaceMatcher: "root.b"}}, ra.GetResourceGrants("resource-events", "list", "get"))

		// The token allows only get, which the actor lacks in root.a.
		ra.SetPermissions([]aschema.Permission{get("root.**")})
		require.Equal(t, []ResourceGrant{{NamespaceMatcher: "root.b"}}, ra.GetResourceGrants("resource-events", "list", "get"))
	})
}

func TestConstrainResourceGrants(t *testing.T) {
	grants := []ResourceGrant{{NamespaceMatcher: "root.a.**"}, {NamespaceMatcher: "root.b", ResourceIds: []string{"cxn_1"}}}

	// A narrower filter narrows the grant, and a broader one changes nothing.
	require.Equal(t, []ResourceGrant{{NamespaceMatcher: "root.a.x"}}, ConstrainResourceGrants(grants, "root.a.x"))
	require.Equal(t, grants, ConstrainResourceGrants(grants, "root.**"))

	// A filter outside every grant leaves nothing.
	require.Nil(t, ConstrainResourceGrants(grants, "root.c.**"))
}
