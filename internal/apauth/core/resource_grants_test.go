package core

import (
	"testing"

	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/stretchr/testify/require"
)

// listConnections allows listing connections in ns, optionally limited to
// ids.
func listConnections(ns string, ids ...string) aschema.Permission {
	return aschema.Permission{
		Namespace:   ns,
		Resources:   []string{"connections"},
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
					Resources: []string{"connectors"},
					Verbs:     []string{"list"}},
				{
					Namespace: "root.**",
					Resources: []string{"connections"},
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
				listConnections("root.a", "cxn_2", "cxn_1", "cxn_2"),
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
				listConnections("root.a.b"),
				listConnections("root.a.**"),
				listConnections("root.a", "cxn_1"),
				listConnections("root.a.**"),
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
				listConnections("root.a", "cxn_2"),
				listConnections("root.a", "cxn_1"),
				listConnections("root.a.**", "cxn_1"),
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
				listConnections("root.a", "cxn_1"),
				listConnections("root.a"),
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
				listConnections("root.**", "cxn_1"),
				listConnections("root.a"),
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
				listConnections("root.a.**", "cxn_1", "cxn_2"),
			},
			restrictions: []aschema.Permission{
				listConnections("root.a.b", "cxn_2", "cxn_3"),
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
				listConnections("root.a", "cxn_1"),
			},
			restrictions: []aschema.Permission{
				listConnections("root.a", "cxn_2"),
			},
		},
		{
			name:        "a restriction for another resource grants nothing",
			permissions: aschema.AllPermissions(),
			restrictions: []aschema.Permission{
				{
					Namespace: "root.**",
					Resources: []string{"connectors"},
					Verbs:     []string{"list"},
				},
			},
		},
		{
			name: "templated namespaces render, and unrenderable ones grant nothing",
			permissions: []aschema.Permission{
				listConnections("root.{{labels.team}}"),
				listConnections("root.{{labels.missing}}.**"),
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
				listConnections("root.a", ""),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ra := &RequestAuth{
				actor:       &Actor{Namespace: "root", Labels: map[string]string{"team": "a"}, Permissions: tt.permissions},
				permissions: tt.restrictions,
			}
			require.Equal(t, tt.expected, ra.GetResourceGrants("connections", "list"))
		})
	}

	t.Run("each resource and verb gets its own grants", func(t *testing.T) {
		// One actor browses shared connectors, manages its own connections and
		// may proxy through a single connection.
		ra := &RequestAuth{
			actor: &Actor{
				Namespace: "root",
				Permissions: []aschema.Permission{
					{
						Namespace: "root.shared",
						Resources: []string{"connectors"},
						Verbs:     []string{"list", "get"},
					},
					{
						Namespace: "root.a.**",
						Resources: []string{"connections"},
						Verbs:     []string{"list", "get"},
					},
					{
						Namespace:   "root.a",
						Resources:   []string{"connections"},
						ResourceIds: []string{"cxn_1"},
						Verbs:       []string{"proxy"},
					},
				},
			},
		}

		require.Equal(t, []ResourceGrant{{NamespaceMatcher: "root.shared"}}, ra.GetResourceGrants("connectors", "list"))
		require.Equal(t, []ResourceGrant{{NamespaceMatcher: "root.a.**"}}, ra.GetResourceGrants("connections", "get"))
		require.Equal(t, []ResourceGrant{{NamespaceMatcher: "root.a", ResourceIds: []string{"cxn_1"}}}, ra.GetResourceGrants("connections", "proxy"))

		// Permissions on one resource or verb say nothing about another.
		require.Nil(t, ra.GetResourceGrants("connectors", "proxy"))
		require.Nil(t, ra.GetResourceGrants("actors", "list"))
	})

	t.Run("unauthenticated requests have no grants", func(t *testing.T) {
		require.Nil(t, NewUnauthenticatedRequestAuth().GetResourceGrants("connections", "list"))
		require.Nil(t, (*RequestAuth)(nil).GetResourceGrants("connections", "list"))
	})

	t.Run("permissions outside the actor's namespace grant nothing", func(t *testing.T) {
		// A stored permission above the actor is cut down to its own subtree.
		ra := &RequestAuth{actor: &Actor{Namespace: "root.a", Permissions: []aschema.Permission{listConnections("root.**"), listConnections("root.b")}}}
		require.Equal(t, []ResourceGrant{{NamespaceMatcher: "root.a.**"}}, ra.GetResourceGrants("connections", "list"))
	})

	t.Run("verbs are combined, but each must pass both permission sets", func(t *testing.T) {
		get := func(ns string) aschema.Permission {
			p := listConnections(ns)
			p.Verbs = []string{"get"}
			return p
		}

		// Either verb is enough, so both namespaces are covered.
		ra := &RequestAuth{actor: &Actor{Namespace: "root", Permissions: []aschema.Permission{listConnections("root.a"), get("root.b")}}}
		require.Equal(t, []ResourceGrant{{NamespaceMatcher: "root.a"}, {NamespaceMatcher: "root.b"}}, ra.GetResourceGrants("connections", "list", "get"))

		// The token allows only get, which the actor lacks in root.a.
		ra.SetPermissions([]aschema.Permission{get("root.**")})
		require.Equal(t, []ResourceGrant{{NamespaceMatcher: "root.b"}}, ra.GetResourceGrants("connections", "list", "get"))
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
