package database

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/httperr"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/sqlh"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	clock "k8s.io/utils/clock/testing"
)

func TestNamespaces(t *testing.T) {
	t.Run("advanceNamespaceState", func(t *testing.T) {
		tests := []struct {
			cur  NamespaceState
			next NamespaceState
			want NamespaceState
		}{
			{
				cur:  NamespaceStateActive,
				next: NamespaceStateDestroying,
				want: NamespaceStateDestroying,
			},
			{
				cur:  NamespaceStateDestroying,
				next: NamespaceStateDestroyed,
				want: NamespaceStateDestroyed,
			},
			{
				cur:  NamespaceStateDestroyed,
				next: NamespaceStateActive,
				want: NamespaceStateDestroyed,
			},
			{
				cur:  NamespaceState(""),
				next: NamespaceStateActive,
				want: NamespaceStateActive,
			},
		}
		for _, test := range tests {
			t.Run(fmt.Sprintf("'%s' -> '%s'", test.cur, test.next), func(t *testing.T) {
				got := advanceNamespaceState(test.cur, test.next)
				require.Equal(t, test.want, got)
			})
		}
	})
	t.Run("basic", func(t *testing.T) {
		_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
		now := time.Date(1955, time.November, 5, 6, 29, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		_, err := rawDb.Exec(`DELETE FROM namespaces`)
		require.NoError(t, err)

		sql := `
INSERT INTO namespaces 
(path,                   depth, state,       created_at,            updated_at,            deleted_at) VALUES 
('root',                 0,     'active',    '2023-10-01 00:00:00', '2023-11-01 00:00:00', null),
('root.prod',            1,     'active',    '2023-10-02 00:00:00', '2023-11-02 00:00:00', null),
('root.prod.12345',      2,     'active',    '2023-10-04 00:00:00', '2023-11-03 00:00:00', null),
('root.prod.54321',      2,     'active',    '2023-10-03 00:00:00', '2023-11-04 00:00:00', null),
('root.prod.99999',      2,     'destroyed', '2023-10-03 03:00:00', '2023-11-04 01:00:00', null),
('root.prod-like',       1,     'active',    '2023-10-02 00:00:00', '2023-11-02 00:00:00', null),
('root.prod-like.77777', 2,     'destroyed', '2023-10-03 03:00:00', '2023-11-04 02:00:00', null),
('root.prod.88888',      2,     'destroyed', '2023-10-03 04:00:00', '2023-11-04 04:00:00', '2023-11-04 05:00:00'),
('root.dev',             1,     'active',    '2023-10-02 01:00:00', '2023-11-05 00:00:00', null)
`
		_, err = rawDb.Exec(sql)
		require.NoError(t, err)

		ns, err := db.GetNamespace(ctx, sconfig.RootNamespace)
		require.NoError(t, err)
		require.Equal(t, sconfig.RootNamespace, ns.Path)
		require.Equal(t, NamespaceStateActive, ns.State)

		// Namespace doesn't exist
		ns, err = db.GetNamespace(ctx, "does-not-exist")
		require.ErrorIs(t, err, ErrNotFound)
		require.Nil(t, ns)

		pr := db.ListNamespacesBuilder().
			ForPathPrefix("root.prod").
			OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByDesc).
			FetchPage(ctx)
		require.NoError(t, pr.Error)
		require.Len(t, pr.Results, 4)
		require.Equal(t, pr.Results[0].Path, "root.prod.12345")
		require.Equal(t, pr.Results[1].Path, "root.prod.99999")
		require.Equal(t, pr.Results[2].Path, "root.prod.54321")
		require.Equal(t, pr.Results[3].Path, "root.prod")

		pr = db.ListNamespacesBuilder().
			ForDepth(2).
			OrderBy(NamespaceOrderByUpdatedAt, pagination.OrderByDesc).
			FetchPage(ctx)
		require.NoError(t, pr.Error)
		require.Len(t, pr.Results, 4)
		require.Equal(t, pr.Results[0].Path, "root.prod-like.77777")
		require.Equal(t, pr.Results[1].Path, "root.prod.99999")
		require.Equal(t, pr.Results[2].Path, "root.prod.54321")
		require.Equal(t, pr.Results[3].Path, "root.prod.12345")

		pr = db.ListNamespacesBuilder().
			ForChildrenOf("root.prod").
			OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByDesc).
			FetchPage(ctx)
		require.NoError(t, pr.Error)
		require.Len(t, pr.Results, 3)
		require.Equal(t, pr.Results[0].Path, "root.prod.12345")
		require.Equal(t, pr.Results[1].Path, "root.prod.99999")
		require.Equal(t, pr.Results[2].Path, "root.prod.54321")

		pr = db.ListNamespacesBuilder().
			ForNamespaceMatcher("root.prod").
			OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByDesc).
			FetchPage(ctx)
		require.NoError(t, pr.Error)
		require.Len(t, pr.Results, 1)
		require.Equal(t, pr.Results[0].Path, "root.prod")

		pr = db.ListNamespacesBuilder().
			ForNamespaceMatcher("root.prod.**").
			OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByDesc).
			FetchPage(ctx)
		require.NoError(t, pr.Error)
		require.Len(t, pr.Results, 4)
		require.Equal(t, pr.Results[0].Path, "root.prod.12345")
		require.Equal(t, pr.Results[1].Path, "root.prod.99999")
		require.Equal(t, pr.Results[2].Path, "root.prod.54321")
		require.Equal(t, pr.Results[3].Path, "root.prod")

		// Invalid matcher
		pr = db.ListNamespacesBuilder().
			ForNamespaceMatcher("root.prod**").
			OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByDesc).
			FetchPage(ctx)
		require.Error(t, pr.Error)

		pr = db.ListNamespacesBuilder().
			ForPathPrefix("root.prod").
			ForState(NamespaceStateDestroyed).
			OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByDesc).
			FetchPage(ctx)
		require.NoError(t, pr.Error)
		require.Len(t, pr.Results, 1)
		require.Equal(t, pr.Results[0].Path, "root.prod.99999")

		pr = db.ListNamespacesBuilder().
			ForPathPrefix("root.prod").
			ForState(NamespaceStateDestroyed).
			IncludeDeleted().
			OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByDesc).
			FetchPage(ctx)
		require.NoError(t, pr.Error)
		require.Len(t, pr.Results, 2)
		require.Equal(t, pr.Results[0].Path, "root.prod.88888")
		require.Equal(t, pr.Results[1].Path, "root.prod.99999")

		count := 0
		err = db.
			ListNamespacesBuilder().
			Enumerate(ctx, func(page pagination.PageResult[Namespace]) (pagination.KeepGoing, error) {
				count += len(page.Results)
				return pagination.Continue, nil
			})
		require.NoError(t, err)
		require.Equal(t, count, 8)
	})
	t.Run("CreateNamespace", func(t *testing.T) {
		t.Run("creates a new namespace", func(t *testing.T) {
			// Setup
			_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := rawDb.Exec(`DELETE FROM namespaces`)
			require.NoError(t, err)

			ns := &Namespace{
				Path:  sconfig.RootNamespace,
				State: NamespaceStateActive,
			}

			// Test
			err = db.CreateNamespace(ctx, ns)
			require.NoError(t, err)

			// Verify
			saveNs, err := db.GetNamespace(ctx, ns.Path)
			require.NoError(t, err)
			require.NotNil(t, saveNs)
			require.Equal(t, ns.Path, saveNs.Path)
		})

		t.Run("creates a child namespace", func(t *testing.T) {
			// Setup
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			ns := &Namespace{
				Path:  "root.child",
				State: NamespaceStateActive,
			}

			err := db.CreateNamespace(ctx, ns)
			require.NoError(t, err)

			// Verify
			saveNs, err := db.GetNamespace(ctx, ns.Path)
			require.NoError(t, err)
			require.NotNil(t, saveNs)
			require.Equal(t, ns.Path, saveNs.Path)
		})

		t.Run("refuses to create a namespace with invalid name", func(t *testing.T) {
			// Setup
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			ns := &Namespace{
				Path:  "root.#invalid#",
				State: NamespaceStateActive,
			}

			err := db.CreateNamespace(ctx, ns)
			require.Error(t, err)

			// Verify
			saveNs, err := db.GetNamespace(ctx, ns.Path)
			require.ErrorIs(t, err, ErrNotFound)
			require.Nil(t, saveNs)
		})

		t.Run("refuses to create an un-rooted namespace", func(t *testing.T) {
			// Setup
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			ns := &Namespace{
				Path:  "child",
				State: NamespaceStateActive,
			}

			err := db.CreateNamespace(ctx, ns)
			require.Error(t, err)

			// Verify
			saveNs, err := db.GetNamespace(ctx, ns.Path)
			require.ErrorIs(t, err, ErrNotFound)
			require.Nil(t, saveNs)
		})

		t.Run("refuses to create a namespace where parent doesn't exist", func(t *testing.T) {
			// Setup
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			ns := &Namespace{
				Path:  "root.does-not-exist.child",
				State: NamespaceStateActive,
			}

			err := db.CreateNamespace(ctx, ns)
			require.Error(t, err)

			// Verify
			saveNs, err := db.GetNamespace(ctx, ns.Path)
			require.ErrorIs(t, err, ErrNotFound)
			require.Nil(t, saveNs)
		})

		t.Run("refuses to create a namespace where parent is deleted", func(t *testing.T) {
			// Setup
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			ns := &Namespace{
				Path:  "root.parent",
				State: NamespaceStateActive,
			}

			err := db.CreateNamespace(ctx, ns)
			require.NoError(t, err)

			err = db.DeleteNamespace(ctx, ns.Path)
			require.NoError(t, err)

			ns = &Namespace{
				Path:  "root.does-not-exist.child",
				State: NamespaceStateActive,
			}

			err = db.CreateNamespace(ctx, ns)
			require.Error(t, err)

			// Verify
			saveNs, err := db.GetNamespace(ctx, ns.Path)
			require.ErrorIs(t, err, ErrNotFound)
			require.Nil(t, saveNs)
		})
	})
	t.Run("GetNamespace", func(t *testing.T) {
		// Setup
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		retrieved, err := db.GetNamespace(ctx, sconfig.RootNamespace)
		require.NoError(t, err)
		require.Equal(t, sconfig.RootNamespace, retrieved.Path)
		require.Equal(t, NamespaceStateActive, retrieved.State)
	})
	t.Run("DeleteNamespace", func(t *testing.T) {
		// Setup
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		retrieved, err := db.GetNamespace(ctx, sconfig.RootNamespace)
		require.NoError(t, err)
		require.Equal(t, sconfig.RootNamespace, retrieved.Path)

		err = db.DeleteNamespace(ctx, sconfig.RootNamespace)
		require.NoError(t, err)

		retrieved, err = db.GetNamespace(ctx, sconfig.RootNamespace)
		require.ErrorIs(t, err, ErrNotFound)
		require.Nil(t, retrieved)
	})
	t.Run("SetNamespaceState", func(t *testing.T) {
		// Setup
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		retrieved, err := db.GetNamespace(ctx, sconfig.RootNamespace)
		require.NoError(t, err)
		require.Equal(t, sconfig.RootNamespace, retrieved.Path)
		require.Equal(t, NamespaceStateActive, retrieved.State)

		err = db.SetNamespaceState(ctx, sconfig.RootNamespace, NamespaceStateDestroying)
		require.NoError(t, err)

		retrieved, err = db.GetNamespace(ctx, sconfig.RootNamespace)
		require.NoError(t, err)
		require.Equal(t, sconfig.RootNamespace, sconfig.RootNamespace)
		require.Equal(t, NamespaceStateDestroying, retrieved.State)
	})
	t.Run("SetNamespaceState returns not found for soft-deleted namespace", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		// Verify the root namespace exists
		retrieved, err := db.GetNamespace(ctx, sconfig.RootNamespace)
		require.NoError(t, err)
		require.Equal(t, sconfig.RootNamespace, retrieved.Path)

		// Soft-delete the namespace
		err = db.DeleteNamespace(ctx, sconfig.RootNamespace)
		require.NoError(t, err)

		// Attempting to set state on a soft-deleted namespace should return ErrNotFound
		err = db.SetNamespaceState(ctx, sconfig.RootNamespace, NamespaceStateDestroying)
		require.ErrorIs(t, err, ErrNotFound)
	})
	t.Run("normalize", func(t *testing.T) {
		val := Namespace{
			Path:  "root.prod.12345",
			State: NamespaceStateDestroying,
		}

		val.normalize()
		require.Equal(t, "root.prod.12345", val.Path)
		require.Equal(t, uint64(2), val.depth)
		require.Equal(t, NamespaceStateDestroying, val.State)

		val = Namespace{
			Path: "root",
		}

		val.normalize()
		require.Equal(t, "root", val.Path)
		require.Equal(t, uint64(0), val.depth)
		require.Equal(t, NamespaceStateActive, val.State)
	})
	t.Run("Validate", func(t *testing.T) {
		val := Namespace{
			Path:  "root.prod.12345",
			State: NamespaceStateDestroying,
		}

		err := val.Validate()
		require.NoError(t, err)

		val = Namespace{
			Path:  "",
			State: NamespaceStateDestroying,
		}

		err = val.Validate()
		require.Error(t, err)

		val = Namespace{
			Path: "root",
		}

		err = val.Validate()
		require.Error(t, err)
	})
	t.Run("ForNamespaceMatchers", func(t *testing.T) {
		_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
		now := time.Date(1955, time.November, 5, 6, 29, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		_, err := rawDb.Exec(`DELETE FROM namespaces`)
		require.NoError(t, err)

		sql := `
INSERT INTO namespaces
(path,                   depth, state,       created_at,            updated_at,            deleted_at) VALUES
('root',                 0,     'active',    '2023-10-01 00:00:00', '2023-11-01 00:00:00', null),
('root.prod',            1,     'active',    '2023-10-02 00:00:00', '2023-11-02 00:00:00', null),
('root.prod.tenant1',    2,     'active',    '2023-10-03 00:00:00', '2023-11-03 00:00:00', null),
('root.prod.tenant2',    2,     'active',    '2023-10-04 00:00:00', '2023-11-04 00:00:00', null),
('root.staging',         1,     'active',    '2023-10-05 00:00:00', '2023-11-05 00:00:00', null),
('root.staging.tenant1', 2,     'active',    '2023-10-06 00:00:00', '2023-11-06 00:00:00', null),
('root.dev',             1,     'active',    '2023-10-07 00:00:00', '2023-11-07 00:00:00', null)
`
		_, err = rawDb.Exec(sql)
		require.NoError(t, err)

		t.Run("empty matchers returns all", func(t *testing.T) {
			pr := db.ListNamespacesBuilder().
				ForNamespaceMatchers([]string{}).
				OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByAsc).
				FetchPage(ctx)
			require.NoError(t, pr.Error)
			require.Len(t, pr.Results, 7)
		})

		t.Run("single exact matcher", func(t *testing.T) {
			pr := db.ListNamespacesBuilder().
				ForNamespaceMatchers([]string{"root.prod"}).
				FetchPage(ctx)
			require.NoError(t, pr.Error)
			require.Len(t, pr.Results, 1)
			require.Equal(t, "root.prod", pr.Results[0].Path)
		})

		t.Run("single wildcard matcher", func(t *testing.T) {
			pr := db.ListNamespacesBuilder().
				ForNamespaceMatchers([]string{"root.prod.**"}).
				OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByAsc).
				FetchPage(ctx)
			require.NoError(t, pr.Error)
			require.Len(t, pr.Results, 3)
			require.Equal(t, "root.prod", pr.Results[0].Path)
			require.Equal(t, "root.prod.tenant1", pr.Results[1].Path)
			require.Equal(t, "root.prod.tenant2", pr.Results[2].Path)
		})

		t.Run("multiple exact matchers (OR logic)", func(t *testing.T) {
			pr := db.ListNamespacesBuilder().
				ForNamespaceMatchers([]string{"root.prod", "root.staging", "root.dev"}).
				OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByAsc).
				FetchPage(ctx)
			require.NoError(t, pr.Error)
			require.Len(t, pr.Results, 3)
			paths := []string{pr.Results[0].Path, pr.Results[1].Path, pr.Results[2].Path}
			require.Contains(t, paths, "root.prod")
			require.Contains(t, paths, "root.staging")
			require.Contains(t, paths, "root.dev")
		})

		t.Run("multiple wildcard matchers (OR logic)", func(t *testing.T) {
			pr := db.ListNamespacesBuilder().
				ForNamespaceMatchers([]string{"root.prod.**", "root.staging.**"}).
				OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByAsc).
				FetchPage(ctx)
			require.NoError(t, pr.Error)
			require.Len(t, pr.Results, 5)
			paths := make([]string, len(pr.Results))
			for i, r := range pr.Results {
				paths[i] = r.Path
			}
			require.Contains(t, paths, "root.prod")
			require.Contains(t, paths, "root.prod.tenant1")
			require.Contains(t, paths, "root.prod.tenant2")
			require.Contains(t, paths, "root.staging")
			require.Contains(t, paths, "root.staging.tenant1")
		})

		t.Run("mixed exact and wildcard matchers", func(t *testing.T) {
			pr := db.ListNamespacesBuilder().
				ForNamespaceMatchers([]string{"root.prod.**", "root.dev"}).
				OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByAsc).
				FetchPage(ctx)
			require.NoError(t, pr.Error)
			require.Len(t, pr.Results, 4)
			paths := make([]string, len(pr.Results))
			for i, r := range pr.Results {
				paths[i] = r.Path
			}
			require.Contains(t, paths, "root.prod")
			require.Contains(t, paths, "root.prod.tenant1")
			require.Contains(t, paths, "root.prod.tenant2")
			require.Contains(t, paths, "root.dev")
		})

		t.Run("no matching namespaces", func(t *testing.T) {
			pr := db.ListNamespacesBuilder().
				ForNamespaceMatchers([]string{"root.nonexistent"}).
				FetchPage(ctx)
			require.NoError(t, pr.Error)
			require.Len(t, pr.Results, 0)
		})

		t.Run("wildcard matchers are literal", func(t *testing.T) {
			// Add a namespace plus siblings that differ by one character or by case.
			_, err := rawDb.Exec(`
INSERT INTO namespaces
(path,              depth, state,    created_at,            updated_at,            deleted_at) VALUES
('root.team_a',     1,     'active', '2023-10-08 00:00:00', '2023-11-08 00:00:00', null),
('root.team_a.sub', 2,     'active', '2023-10-09 00:00:00', '2023-11-09 00:00:00', null),
('root.teamXa.sub', 2,     'active', '2023-10-10 00:00:00', '2023-11-10 00:00:00', null),
('root.Team_a.sub', 2,     'active', '2023-10-11 00:00:00', '2023-11-11 00:00:00', null)
`)
			require.NoError(t, err)

			// One matcher and several take different paths; neither selects a sibling.
			for _, matchers := range [][]string{{"root.team_a.**"}, {"root.team_a.**", "root.nonexistent"}} {
				pr := db.ListNamespacesBuilder().
					ForNamespaceMatchers(matchers).
					OrderBy(NamespaceOrderByCreatedAt, pagination.OrderByAsc).
					FetchPage(ctx)
				require.NoError(t, pr.Error)
				require.Len(t, pr.Results, 2)
				require.Equal(t, "root.team_a", pr.Results[0].Path)
				require.Equal(t, "root.team_a.sub", pr.Results[1].Path)
			}
		})

		t.Run("invalid matcher returns error", func(t *testing.T) {
			pr := db.ListNamespacesBuilder().
				ForNamespaceMatchers([]string{"root.prod", "invalid**"}).
				FetchPage(ctx)
			require.Error(t, pr.Error)
		})
	})
	t.Run("EnsureNamespaceByPath", func(t *testing.T) {
		t.Run("does not duplicate namespaces", func(t *testing.T) {
			_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.EnsureNamespaceByPath(ctx, "root")
			require.NoError(t, err)
			err = db.EnsureNamespaceByPath(ctx, "root.prod")
			require.NoError(t, err)
			err = db.EnsureNamespaceByPath(ctx, "root.prod.12345")
			require.NoError(t, err)
			err = db.EnsureNamespaceByPath(ctx, "root.prod.12345")
			require.NoError(t, err)

			require.Equal(t, 1, sqlh.MustCount(rawDb, "SELECT COUNT(*) FROM namespaces WHERE path = 'root'"))
			require.Equal(t, 1, sqlh.MustCount(rawDb, "SELECT COUNT(*) FROM namespaces WHERE path = 'root.prod'"))
			require.Equal(t, 1, sqlh.MustCount(rawDb, "SELECT COUNT(*) FROM namespaces WHERE path = 'root.prod.12345'"))
		})

		tests := []struct {
			name        string
			setupSQL    string
			path        string
			expectError bool
		}{
			{
				name:        "creates new namespace successfully",
				path:        "root.newnamespace",
				expectError: false,
			},
			{
				name:        "recursively creates child namespaces",
				path:        "root.child.grandchild.greatgrandchild",
				expectError: false,
			},
			{
				name:        "handles existing active namespace",
				setupSQL:    "INSERT INTO namespaces (path, depth, state, created_at, updated_at) VALUES ('root.active', 0, 'active', '2023-10-01', '2023-10-01');",
				path:        "root.active",
				expectError: false,
			},
			{
				name:        "returns error when namespace is inactive",
				setupSQL:    "INSERT INTO namespaces (path, depth, state, created_at, updated_at) VALUES ('root.inactive', 0, 'destroyed', '2023-10-01', '2023-10-01');",
				path:        "root.inactive",
				expectError: true,
			},
			{
				name:        "fails with invalid namespace path",
				setupSQL:    "",
				path:        "invalid-path-%",
				expectError: true,
			},
			{
				name:        "handles transactional error",
				setupSQL:    "ALTER TABLE namespaces RENAME TO namespaces_temp;", // Breaks table availability
				path:        "root.transactionerror",
				expectError: true,
			},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				// Setup
				_, service, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
				now := time.Date(2023, 10, 15, 12, 0, 0, 0, time.UTC)
				ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

				if test.setupSQL != "" {
					_, err := rawDb.Exec(test.setupSQL)
					require.NoError(t, err)
				}

				// Execute
				err := service.EnsureNamespaceByPath(ctx, test.path)

				// Assertions
				if test.expectError {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
					// Verify namespace exists
					ns, err := service.GetNamespace(ctx, test.path)
					require.NoError(t, err)
					require.Equal(t, test.path, ns.Path)
					require.Equal(t, NamespaceStateActive, ns.State)
				}
			})
		}
	})
	t.Run("UpdateNamespaceLabels", func(t *testing.T) {
		t.Run("set labels on namespace without labels", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.updlabels1",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			updated, err := db.UpdateNamespaceLabels(ctx, "root.updlabels1", map[string]string{
				"env":  "prod",
				"team": "backend",
			})
			require.NoError(t, err)
			require.Equal(t, "prod", updated.Labels["env"])
			require.Equal(t, "backend", updated.Labels["team"])

			// Verify in database
			retrieved, err := db.GetNamespace(ctx, "root.updlabels1")
			require.NoError(t, err)
			require.Equal(t, "prod", retrieved.Labels["env"])
			require.Equal(t, "backend", retrieved.Labels["team"])
		})

		t.Run("replaces all existing labels", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.updlabels2",
				State:  NamespaceStateActive,
				Labels: Labels{"old": "value", "also-old": "value2"},
			})
			require.NoError(t, err)

			updated, err := db.UpdateNamespaceLabels(ctx, "root.updlabels2", map[string]string{
				"new": "label",
			})
			require.NoError(t, err)
			updatedUser, _ := SplitUserAndApxyLabels(updated.Labels)
			require.Equal(t, "label", updatedUser["new"])
			_, existsOld := updatedUser["old"]
			require.False(t, existsOld)
			_, existsAlsoOld := updatedUser["also-old"]
			require.False(t, existsAlsoOld)
			// apxy/ self-implicit labels are preserved across user-driven updates.
			require.Equal(t, "root.updlabels2", updated.Labels["apxy/ns/-/id"])
			require.Equal(t, "updlabels2", updated.Labels["apxy/ns/-/name"])

			// Verify in database
			retrieved, err := db.GetNamespace(ctx, "root.updlabels2")
			require.NoError(t, err)
			retrievedUser, _ := SplitUserAndApxyLabels(retrieved.Labels)
			require.Len(t, retrievedUser, 1)
			require.Equal(t, "label", retrievedUser["new"])
		})

		t.Run("clear labels with empty map", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.updlabels3",
				State:  NamespaceStateActive,
				Labels: Labels{"old": "value"},
			})
			require.NoError(t, err)

			updated, err := db.UpdateNamespaceLabels(ctx, "root.updlabels3", map[string]string{})
			require.NoError(t, err)
			updatedUser, _ := SplitUserAndApxyLabels(updated.Labels)
			require.Empty(t, updatedUser)

			// Verify in database
			retrieved, err := db.GetNamespace(ctx, "root.updlabels3")
			require.NoError(t, err)
			retrievedUser, _ := SplitUserAndApxyLabels(retrieved.Labels)
			require.Empty(t, retrievedUser)
		})

		t.Run("nil labels clears labels", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.updlabels4",
				State:  NamespaceStateActive,
				Labels: Labels{"old": "value"},
			})
			require.NoError(t, err)

			updated, err := db.UpdateNamespaceLabels(ctx, "root.updlabels4", nil)
			require.NoError(t, err)
			updatedUser, _ := SplitUserAndApxyLabels(updated.Labels)
			require.Empty(t, updatedUser)
		})

		t.Run("namespace not found", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.UpdateNamespaceLabels(ctx, "root.nonexistent", map[string]string{"key": "value"})
			require.ErrorIs(t, err, ErrNotFound)
		})

		t.Run("empty path returns error", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.UpdateNamespaceLabels(ctx, "", map[string]string{"key": "value"})
			require.Error(t, err)
		})

		t.Run("invalid label key returns error", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.updlabels5",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			_, err = db.UpdateNamespaceLabels(ctx, "root.updlabels5", map[string]string{
				"": "empty key",
			})
			require.Error(t, err)
		})

		t.Run("updates timestamp", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			clk := clock.NewFakeClock(now)
			ctx := apctx.NewBuilderBackground().WithClock(clk).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.updlabels6",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			original, err := db.GetNamespace(ctx, "root.updlabels6")
			require.NoError(t, err)
			originalUpdatedAt := original.UpdatedAt

			clk.Step(time.Hour)

			updated, err := db.UpdateNamespaceLabels(ctx, "root.updlabels6", map[string]string{"new": "label"})
			require.NoError(t, err)
			require.True(t, updated.UpdatedAt.After(originalUpdatedAt))
		})
	})

	t.Run("PutNamespaceLabels", func(t *testing.T) {
		t.Run("add labels to namespace without labels", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.putlabels1",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			updated, err := db.PutNamespaceLabels(ctx, "root.putlabels1", map[string]string{
				"env":  "prod",
				"team": "backend",
			})
			require.NoError(t, err)
			require.Equal(t, "prod", updated.Labels["env"])
			require.Equal(t, "backend", updated.Labels["team"])

			// Verify in database
			retrieved, err := db.GetNamespace(ctx, "root.putlabels1")
			require.NoError(t, err)
			require.Equal(t, "prod", retrieved.Labels["env"])
			require.Equal(t, "backend", retrieved.Labels["team"])
		})

		t.Run("add labels to namespace with existing labels", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.putlabels2",
				State:  NamespaceStateActive,
				Labels: Labels{"existing": "value"},
			})
			require.NoError(t, err)

			updated, err := db.PutNamespaceLabels(ctx, "root.putlabels2", map[string]string{
				"new": "label",
			})
			require.NoError(t, err)
			require.Equal(t, "value", updated.Labels["existing"])
			require.Equal(t, "label", updated.Labels["new"])
		})

		t.Run("update existing label", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.putlabels3",
				State:  NamespaceStateActive,
				Labels: Labels{"env": "dev"},
			})
			require.NoError(t, err)

			updated, err := db.PutNamespaceLabels(ctx, "root.putlabels3", map[string]string{
				"env": "prod",
			})
			require.NoError(t, err)
			require.Equal(t, "prod", updated.Labels["env"])
		})

		t.Run("multiple labels at once", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.putlabels4",
				State:  NamespaceStateActive,
				Labels: Labels{"keep": "this"},
			})
			require.NoError(t, err)

			updated, err := db.PutNamespaceLabels(ctx, "root.putlabels4", map[string]string{
				"label1": "value1",
				"label2": "value2",
				"label3": "value3",
			})
			require.NoError(t, err)
			require.Equal(t, "this", updated.Labels["keep"])
			require.Equal(t, "value1", updated.Labels["label1"])
			require.Equal(t, "value2", updated.Labels["label2"])
			require.Equal(t, "value3", updated.Labels["label3"])
		})

		t.Run("empty labels map returns current namespace", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.putlabels5",
				State:  NamespaceStateActive,
				Labels: Labels{"existing": "value"},
			})
			require.NoError(t, err)

			updated, err := db.PutNamespaceLabels(ctx, "root.putlabels5", map[string]string{})
			require.NoError(t, err)
			require.Equal(t, "value", updated.Labels["existing"])
		})

		t.Run("namespace not found", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.PutNamespaceLabels(ctx, "root.nonexistent", map[string]string{"key": "value"})
			require.ErrorIs(t, err, ErrNotFound)
		})

		t.Run("empty path returns error", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.PutNamespaceLabels(ctx, "", map[string]string{"key": "value"})
			require.Error(t, err)
		})

		t.Run("invalid label key returns error", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.putlabels6",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			_, err = db.PutNamespaceLabels(ctx, "root.putlabels6", map[string]string{
				"": "empty key",
			})
			require.Error(t, err)
		})

		t.Run("updates timestamp", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			clk := clock.NewFakeClock(now)
			ctx := apctx.NewBuilderBackground().WithClock(clk).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.putlabels7",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			original, err := db.GetNamespace(ctx, "root.putlabels7")
			require.NoError(t, err)
			originalUpdatedAt := original.UpdatedAt

			// Advance the clock
			clk.Step(time.Hour)

			updated, err := db.PutNamespaceLabels(ctx, "root.putlabels7", map[string]string{"new": "label"})
			require.NoError(t, err)
			require.True(t, updated.UpdatedAt.After(originalUpdatedAt))
		})
	})

	t.Run("DeleteNamespaceLabels", func(t *testing.T) {
		t.Run("delete single label", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.dellabels1",
				State:  NamespaceStateActive,
				Labels: Labels{"env": "prod", "team": "backend"},
			})
			require.NoError(t, err)

			updated, err := db.DeleteNamespaceLabels(ctx, "root.dellabels1", []string{"env"})
			require.NoError(t, err)
			_, exists := updated.Labels["env"]
			require.False(t, exists)
			require.Equal(t, "backend", updated.Labels["team"])

			// Verify in database
			retrieved, err := db.GetNamespace(ctx, "root.dellabels1")
			require.NoError(t, err)
			_, exists = retrieved.Labels["env"]
			require.False(t, exists)
			require.Equal(t, "backend", retrieved.Labels["team"])
		})

		t.Run("delete multiple labels", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.dellabels2",
				State:  NamespaceStateActive,
				Labels: Labels{"a": "1", "b": "2", "c": "3", "d": "4"},
			})
			require.NoError(t, err)

			updated, err := db.DeleteNamespaceLabels(ctx, "root.dellabels2", []string{"a", "c"})
			require.NoError(t, err)
			updatedUser, _ := SplitUserAndApxyLabels(updated.Labels)
			require.Len(t, updatedUser, 2)
			_, existsA := updatedUser["a"]
			_, existsC := updatedUser["c"]
			require.False(t, existsA)
			require.False(t, existsC)
			require.Equal(t, "2", updatedUser["b"])
			require.Equal(t, "4", updatedUser["d"])
		})

		t.Run("delete non-existent label is no-op", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.dellabels3",
				State:  NamespaceStateActive,
				Labels: Labels{"existing": "value"},
			})
			require.NoError(t, err)

			updated, err := db.DeleteNamespaceLabels(ctx, "root.dellabels3", []string{"nonexistent"})
			require.NoError(t, err)
			require.Equal(t, "value", updated.Labels["existing"])
		})

		t.Run("delete from namespace without labels", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.dellabels4",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			updated, err := db.DeleteNamespaceLabels(ctx, "root.dellabels4", []string{"any"})
			require.NoError(t, err)
			updatedUser, _ := SplitUserAndApxyLabels(updated.Labels)
			require.Empty(t, updatedUser)
		})

		t.Run("empty keys slice returns current namespace", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.dellabels5",
				State:  NamespaceStateActive,
				Labels: Labels{"existing": "value"},
			})
			require.NoError(t, err)

			updated, err := db.DeleteNamespaceLabels(ctx, "root.dellabels5", []string{})
			require.NoError(t, err)
			require.Equal(t, "value", updated.Labels["existing"])
		})

		t.Run("namespace not found", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.DeleteNamespaceLabels(ctx, "root.nonexistent", []string{"key"})
			require.ErrorIs(t, err, ErrNotFound)
		})

		t.Run("empty path returns error", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.DeleteNamespaceLabels(ctx, "", []string{"key"})
			require.Error(t, err)
		})

		t.Run("updates timestamp", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			clk := clock.NewFakeClock(now)
			ctx := apctx.NewBuilderBackground().WithClock(clk).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:   "root.dellabels6",
				State:  NamespaceStateActive,
				Labels: Labels{"to-delete": "value"},
			})
			require.NoError(t, err)

			original, err := db.GetNamespace(ctx, "root.dellabels6")
			require.NoError(t, err)
			originalUpdatedAt := original.UpdatedAt

			// Advance the clock
			clk.Step(time.Hour)

			updated, err := db.DeleteNamespaceLabels(ctx, "root.dellabels6", []string{"to-delete"})
			require.NoError(t, err)
			require.True(t, updated.UpdatedAt.After(originalUpdatedAt))
		})
	})

	t.Run("UpdateNamespaceAnnotations", func(t *testing.T) {
		t.Run("set annotations on namespace without annotations", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.updannot1",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			updated, err := db.UpdateNamespaceAnnotations(ctx, "root.updannot1", map[string]string{
				"env":  "prod",
				"team": "backend",
			})
			require.NoError(t, err)
			require.Equal(t, "prod", updated.Annotations["env"])
			require.Equal(t, "backend", updated.Annotations["team"])

			// Verify in database
			retrieved, err := db.GetNamespace(ctx, "root.updannot1")
			require.NoError(t, err)
			require.Equal(t, "prod", retrieved.Annotations["env"])
			require.Equal(t, "backend", retrieved.Annotations["team"])
		})

		t.Run("replaces all existing annotations", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.updannot2",
				State:       NamespaceStateActive,
				Annotations: Annotations{"old": "value", "also-old": "value2"},
			})
			require.NoError(t, err)

			updated, err := db.UpdateNamespaceAnnotations(ctx, "root.updannot2", map[string]string{
				"new": "annotation",
			})
			require.NoError(t, err)
			require.Equal(t, "annotation", updated.Annotations["new"])
			_, existsOld := updated.Annotations["old"]
			require.False(t, existsOld)
			_, existsAlsoOld := updated.Annotations["also-old"]
			require.False(t, existsAlsoOld)

			// Verify in database
			retrieved, err := db.GetNamespace(ctx, "root.updannot2")
			require.NoError(t, err)
			require.Len(t, retrieved.Annotations, 1)
			require.Equal(t, "annotation", retrieved.Annotations["new"])
		})

		t.Run("clear annotations with empty map", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.updannot3",
				State:       NamespaceStateActive,
				Annotations: Annotations{"old": "value"},
			})
			require.NoError(t, err)

			updated, err := db.UpdateNamespaceAnnotations(ctx, "root.updannot3", map[string]string{})
			require.NoError(t, err)
			require.Empty(t, updated.Annotations)

			// Verify in database
			retrieved, err := db.GetNamespace(ctx, "root.updannot3")
			require.NoError(t, err)
			require.Empty(t, retrieved.Annotations)
		})

		t.Run("nil annotations clears annotations", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.updannot4",
				State:       NamespaceStateActive,
				Annotations: Annotations{"old": "value"},
			})
			require.NoError(t, err)

			updated, err := db.UpdateNamespaceAnnotations(ctx, "root.updannot4", nil)
			require.NoError(t, err)
			require.Nil(t, updated.Annotations)
		})

		t.Run("namespace not found", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.UpdateNamespaceAnnotations(ctx, "root.nonexistent", map[string]string{"key": "value"})
			require.ErrorIs(t, err, ErrNotFound)
		})

		t.Run("empty path returns error", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.UpdateNamespaceAnnotations(ctx, "", map[string]string{"key": "value"})
			require.Error(t, err)
		})

		t.Run("invalid annotation key returns error", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.updannot5",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			_, err = db.UpdateNamespaceAnnotations(ctx, "root.updannot5", map[string]string{
				"": "empty key",
			})
			require.Error(t, err)
		})

		t.Run("updates timestamp", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			clk := clock.NewFakeClock(now)
			ctx := apctx.NewBuilderBackground().WithClock(clk).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.updannot6",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			original, err := db.GetNamespace(ctx, "root.updannot6")
			require.NoError(t, err)
			originalUpdatedAt := original.UpdatedAt

			clk.Step(time.Hour)

			updated, err := db.UpdateNamespaceAnnotations(ctx, "root.updannot6", map[string]string{"new": "annotation"})
			require.NoError(t, err)
			require.True(t, updated.UpdatedAt.After(originalUpdatedAt))
		})
	})

	t.Run("PutNamespaceAnnotations", func(t *testing.T) {
		t.Run("add annotations to namespace without annotations", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.putannot1",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			updated, err := db.PutNamespaceAnnotations(ctx, "root.putannot1", map[string]string{
				"env":  "prod",
				"team": "backend",
			})
			require.NoError(t, err)
			require.Equal(t, "prod", updated.Annotations["env"])
			require.Equal(t, "backend", updated.Annotations["team"])

			// Verify in database
			retrieved, err := db.GetNamespace(ctx, "root.putannot1")
			require.NoError(t, err)
			require.Equal(t, "prod", retrieved.Annotations["env"])
			require.Equal(t, "backend", retrieved.Annotations["team"])
		})

		t.Run("add annotations to namespace with existing annotations", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.putannot2",
				State:       NamespaceStateActive,
				Annotations: Annotations{"existing": "value"},
			})
			require.NoError(t, err)

			updated, err := db.PutNamespaceAnnotations(ctx, "root.putannot2", map[string]string{
				"new": "annotation",
			})
			require.NoError(t, err)
			require.Equal(t, "value", updated.Annotations["existing"])
			require.Equal(t, "annotation", updated.Annotations["new"])
		})

		t.Run("update existing annotation", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.putannot3",
				State:       NamespaceStateActive,
				Annotations: Annotations{"env": "dev"},
			})
			require.NoError(t, err)

			updated, err := db.PutNamespaceAnnotations(ctx, "root.putannot3", map[string]string{
				"env": "prod",
			})
			require.NoError(t, err)
			require.Equal(t, "prod", updated.Annotations["env"])
		})

		t.Run("multiple annotations at once", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.putannot4",
				State:       NamespaceStateActive,
				Annotations: Annotations{"keep": "this"},
			})
			require.NoError(t, err)

			updated, err := db.PutNamespaceAnnotations(ctx, "root.putannot4", map[string]string{
				"annot1": "value1",
				"annot2": "value2",
				"annot3": "value3",
			})
			require.NoError(t, err)
			require.Equal(t, "this", updated.Annotations["keep"])
			require.Equal(t, "value1", updated.Annotations["annot1"])
			require.Equal(t, "value2", updated.Annotations["annot2"])
			require.Equal(t, "value3", updated.Annotations["annot3"])
		})

		t.Run("empty annotations map returns current namespace", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.putannot5",
				State:       NamespaceStateActive,
				Annotations: Annotations{"existing": "value"},
			})
			require.NoError(t, err)

			updated, err := db.PutNamespaceAnnotations(ctx, "root.putannot5", map[string]string{})
			require.NoError(t, err)
			require.Equal(t, "value", updated.Annotations["existing"])
		})

		t.Run("namespace not found", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.PutNamespaceAnnotations(ctx, "root.nonexistent", map[string]string{"key": "value"})
			require.ErrorIs(t, err, ErrNotFound)
		})

		t.Run("empty path returns error", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.PutNamespaceAnnotations(ctx, "", map[string]string{"key": "value"})
			require.Error(t, err)
		})

		t.Run("invalid annotation key returns error", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.putannot6",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			_, err = db.PutNamespaceAnnotations(ctx, "root.putannot6", map[string]string{
				"": "empty key",
			})
			require.Error(t, err)
		})

		t.Run("updates timestamp", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			clk := clock.NewFakeClock(now)
			ctx := apctx.NewBuilderBackground().WithClock(clk).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.putannot7",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			original, err := db.GetNamespace(ctx, "root.putannot7")
			require.NoError(t, err)
			originalUpdatedAt := original.UpdatedAt

			// Advance the clock
			clk.Step(time.Hour)

			updated, err := db.PutNamespaceAnnotations(ctx, "root.putannot7", map[string]string{"new": "annotation"})
			require.NoError(t, err)
			require.True(t, updated.UpdatedAt.After(originalUpdatedAt))
		})
	})

	t.Run("DeleteNamespaceAnnotations", func(t *testing.T) {
		t.Run("delete single annotation", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.delannot1",
				State:       NamespaceStateActive,
				Annotations: Annotations{"env": "prod", "team": "backend"},
			})
			require.NoError(t, err)

			updated, err := db.DeleteNamespaceAnnotations(ctx, "root.delannot1", []string{"env"})
			require.NoError(t, err)
			_, exists := updated.Annotations["env"]
			require.False(t, exists)
			require.Equal(t, "backend", updated.Annotations["team"])

			// Verify in database
			retrieved, err := db.GetNamespace(ctx, "root.delannot1")
			require.NoError(t, err)
			_, exists = retrieved.Annotations["env"]
			require.False(t, exists)
			require.Equal(t, "backend", retrieved.Annotations["team"])
		})

		t.Run("delete multiple annotations", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.delannot2",
				State:       NamespaceStateActive,
				Annotations: Annotations{"a": "1", "b": "2", "c": "3", "d": "4"},
			})
			require.NoError(t, err)

			updated, err := db.DeleteNamespaceAnnotations(ctx, "root.delannot2", []string{"a", "c"})
			require.NoError(t, err)
			require.Len(t, updated.Annotations, 2)
			_, existsA := updated.Annotations["a"]
			_, existsC := updated.Annotations["c"]
			require.False(t, existsA)
			require.False(t, existsC)
			require.Equal(t, "2", updated.Annotations["b"])
			require.Equal(t, "4", updated.Annotations["d"])
		})

		t.Run("delete non-existent annotation is no-op", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.delannot3",
				State:       NamespaceStateActive,
				Annotations: Annotations{"existing": "value"},
			})
			require.NoError(t, err)

			updated, err := db.DeleteNamespaceAnnotations(ctx, "root.delannot3", []string{"nonexistent"})
			require.NoError(t, err)
			require.Equal(t, "value", updated.Annotations["existing"])
		})

		t.Run("delete from namespace without annotations", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.delannot4",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			updated, err := db.DeleteNamespaceAnnotations(ctx, "root.delannot4", []string{"any"})
			require.NoError(t, err)
			require.Empty(t, updated.Annotations)
		})

		t.Run("empty keys slice returns current namespace", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.delannot5",
				State:       NamespaceStateActive,
				Annotations: Annotations{"existing": "value"},
			})
			require.NoError(t, err)

			updated, err := db.DeleteNamespaceAnnotations(ctx, "root.delannot5", []string{})
			require.NoError(t, err)
			require.Equal(t, "value", updated.Annotations["existing"])
		})

		t.Run("namespace not found", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.DeleteNamespaceAnnotations(ctx, "root.nonexistent", []string{"key"})
			require.ErrorIs(t, err, ErrNotFound)
		})

		t.Run("empty path returns error", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := db.DeleteNamespaceAnnotations(ctx, "", []string{"key"})
			require.Error(t, err)
		})

		t.Run("updates timestamp", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			clk := clock.NewFakeClock(now)
			ctx := apctx.NewBuilderBackground().WithClock(clk).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:        "root.delannot6",
				State:       NamespaceStateActive,
				Annotations: Annotations{"to-delete": "value"},
			})
			require.NoError(t, err)

			original, err := db.GetNamespace(ctx, "root.delannot6")
			require.NoError(t, err)
			originalUpdatedAt := original.UpdatedAt

			// Advance the clock
			clk.Step(time.Hour)

			updated, err := db.DeleteNamespaceAnnotations(ctx, "root.delannot6", []string{"to-delete"})
			require.NoError(t, err)
			require.True(t, updated.UpdatedAt.After(originalUpdatedAt))
		})
	})

	t.Run("CreateNamespaceWithEncryptionKeyId", func(t *testing.T) {
		t.Run("round-trips encryption key id through create and get", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			ekId := apid.New(apid.PrefixKey)
			require.NoError(t, db.CreateKey(ctx, &Key{
				Id:        ekId,
				Namespace: "root",
				State:     KeyStateActive,
			}))

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.roundtrip",
				State: NamespaceStateActive,
				KeyId: &ekId,
			})
			require.NoError(t, err)

			retrieved, err := db.GetNamespace(ctx, "root.roundtrip")
			require.NoError(t, err)
			require.NotNil(t, retrieved.KeyId)
			require.Equal(t, ekId, *retrieved.KeyId)
		})

		t.Run("nil encryption key id round-trips as nil", func(t *testing.T) {
			_, db := MustApplyBlankTestDbConfig(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			err := db.CreateNamespace(ctx, &Namespace{
				Path:  "root.nilkey",
				State: NamespaceStateActive,
			})
			require.NoError(t, err)

			retrieved, err := db.GetNamespace(ctx, "root.nilkey")
			require.NoError(t, err)
			require.Nil(t, retrieved.KeyId)
		})
	})

	t.Run("EnumerateNamespaceEncryptionTargets", func(t *testing.T) {
		t.Run("returns all non-deleted namespaces with encryption fields", func(t *testing.T) {
			_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := rawDb.Exec(`DELETE FROM namespaces`)
			require.NoError(t, err)

			ekId1 := apid.New(apid.PrefixKey)
			ekId2 := apid.New(apid.PrefixKey)
			dekId1 := apid.New(apid.PrefixDataEncryptionKey)

			_, err = rawDb.Exec(fmt.Sprintf(`
INSERT INTO namespaces
(path, depth, state, key_id, target_data_encryption_key_id, created_at, updated_at, deleted_at) VALUES
('root',           0, 'active', NULL,  NULL,  '2023-10-01 00:00:00', '2023-10-01 00:00:00', null),
('root.ns1',       1, 'active', '%s',  NULL,  '2023-10-02 00:00:00', '2023-10-02 00:00:00', null),
('root.ns2',       1, 'active', '%s',  '%s',  '2023-10-03 00:00:00', '2023-10-03 00:00:00', null),
('root.ns3',       1, 'active', NULL,  NULL,  '2023-10-04 00:00:00', '2023-10-04 00:00:00', '2023-10-05 00:00:00')
`, ekId1, ekId2, dekId1))
			require.NoError(t, err)

			var collected []NamespaceEncryptionTarget
			err = db.EnumerateNamespaceEncryptionTargets(ctx,
				func(targets []NamespaceEncryptionTarget, lastPage bool) ([]NamespaceTargetDataEncryptionKeyUpdate, pagination.KeepGoing, error) {
					collected = append(collected, targets...)
					return nil, pagination.Continue, nil
				},
			)
			require.NoError(t, err)

			// Should exclude deleted namespace (root.ns3)
			require.Len(t, collected, 3)

			// Results ordered by depth, then path
			require.Equal(t, "root", collected[0].Path)
			require.Equal(t, uint64(0), collected[0].Depth)
			require.Nil(t, collected[0].KeyId)
			require.Nil(t, collected[0].TargetDataEncryptionKeyId)

			require.Equal(t, "root.ns1", collected[1].Path)
			require.Equal(t, uint64(1), collected[1].Depth)
			require.NotNil(t, collected[1].KeyId)
			require.Equal(t, ekId1, *collected[1].KeyId)
			require.Nil(t, collected[1].TargetDataEncryptionKeyId)

			require.Equal(t, "root.ns2", collected[2].Path)
			require.Equal(t, uint64(1), collected[2].Depth)
			require.NotNil(t, collected[2].KeyId)
			require.Equal(t, ekId2, *collected[2].KeyId)
			require.NotNil(t, collected[2].TargetDataEncryptionKeyId)
			require.Equal(t, dekId1, *collected[2].TargetDataEncryptionKeyId)
		})

		t.Run("callback can update target data encryption key", func(t *testing.T) {
			_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			clk := clock.NewFakeClock(now)
			ctx := apctx.NewBuilderBackground().WithClock(clk).Build()

			_, err := rawDb.Exec(`DELETE FROM namespaces`)
			require.NoError(t, err)

			ekId := apid.New(apid.PrefixKey)
			newDekId := apid.New(apid.PrefixDataEncryptionKey)

			_, err = rawDb.Exec(fmt.Sprintf(`
INSERT INTO namespaces
(path, depth, state, key_id, created_at, updated_at, deleted_at) VALUES
('root',       0, 'active', NULL, '2023-10-01 00:00:00', '2023-10-01 00:00:00', null),
('root.ns1',   1, 'active', '%s', '2023-10-02 00:00:00', '2023-10-02 00:00:00', null)
`, ekId))
			require.NoError(t, err)

			err = db.EnumerateNamespaceEncryptionTargets(ctx,
				func(targets []NamespaceEncryptionTarget, lastPage bool) ([]NamespaceTargetDataEncryptionKeyUpdate, pagination.KeepGoing, error) {
					var updates []NamespaceTargetDataEncryptionKeyUpdate
					for _, t := range targets {
						if t.KeyId != nil {
							updates = append(updates, NamespaceTargetDataEncryptionKeyUpdate{
								Path:                      t.Path,
								TargetDataEncryptionKeyId: newDekId,
							})
						}
					}
					return updates, pagination.Continue, nil
				},
			)
			require.NoError(t, err)

			// Verify the update was persisted
			var targetEkvId *apid.ID
			var targetUpdatedAt *time.Time
			var updatedAt time.Time
			err = rawDb.QueryRow(
				`SELECT target_data_encryption_key_id, target_data_encryption_key_updated_at, updated_at FROM namespaces WHERE path = 'root.ns1'`,
			).Scan(&targetEkvId, &targetUpdatedAt, &updatedAt)
			require.NoError(t, err)
			require.NotNil(t, targetEkvId)
			require.Equal(t, newDekId, *targetEkvId)
			require.NotNil(t, targetUpdatedAt)
			require.True(t, now.Equal(*targetUpdatedAt), "targetUpdatedAt should match the clock time")
			require.True(t, now.Equal(updatedAt), "updatedAt should match the clock time")

			// Verify namespace without encryption key was NOT updated
			var rootTargetEkvId *apid.ID
			err = rawDb.QueryRow(
				`SELECT target_data_encryption_key_id FROM namespaces WHERE path = 'root'`,
			).Scan(&rootTargetEkvId)
			require.NoError(t, err)
			require.Nil(t, rootTargetEkvId)
		})

		t.Run("callback can stop early", func(t *testing.T) {
			_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := rawDb.Exec(`DELETE FROM namespaces`)
			require.NoError(t, err)

			_, err = rawDb.Exec(`
INSERT INTO namespaces
(path, depth, state, created_at, updated_at, deleted_at) VALUES
('root',       0, 'active', '2023-10-01 00:00:00', '2023-10-01 00:00:00', null),
('root.ns1',   1, 'active', '2023-10-02 00:00:00', '2023-10-02 00:00:00', null),
('root.ns2',   1, 'active', '2023-10-03 00:00:00', '2023-10-03 00:00:00', null)
`)
			require.NoError(t, err)

			callCount := 0
			err = db.EnumerateNamespaceEncryptionTargets(ctx,
				func(targets []NamespaceEncryptionTarget, lastPage bool) ([]NamespaceTargetDataEncryptionKeyUpdate, pagination.KeepGoing, error) {
					callCount++
					return nil, pagination.Stop, nil // stop immediately
				},
			)
			require.NoError(t, err)
			require.Equal(t, 1, callCount)
		})

		t.Run("callback error is propagated", func(t *testing.T) {
			_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := rawDb.Exec(`DELETE FROM namespaces`)
			require.NoError(t, err)

			_, err = rawDb.Exec(`
INSERT INTO namespaces
(path, depth, state, created_at, updated_at, deleted_at) VALUES
('root', 0, 'active', '2023-10-01 00:00:00', '2023-10-01 00:00:00', null)
`)
			require.NoError(t, err)

			expectedErr := fmt.Errorf("test error")
			err = db.EnumerateNamespaceEncryptionTargets(ctx,
				func(targets []NamespaceEncryptionTarget, lastPage bool) ([]NamespaceTargetDataEncryptionKeyUpdate, pagination.KeepGoing, error) {
					return nil, pagination.Stop, expectedErr
				},
			)
			require.ErrorIs(t, err, expectedErr)
		})

		t.Run("empty database returns no results", func(t *testing.T) {
			_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := rawDb.Exec(`DELETE FROM namespaces`)
			require.NoError(t, err)

			callCount := 0
			err = db.EnumerateNamespaceEncryptionTargets(ctx,
				func(targets []NamespaceEncryptionTarget, lastPage bool) ([]NamespaceTargetDataEncryptionKeyUpdate, pagination.KeepGoing, error) {
					callCount++
					require.Empty(t, targets)
					require.True(t, lastPage)
					return nil, pagination.Continue, nil
				},
			)
			require.NoError(t, err)
			require.Equal(t, 1, callCount)
		})

		t.Run("lastPage flag is correct", func(t *testing.T) {
			_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
			now := time.Date(2023, time.October, 15, 12, 0, 0, 0, time.UTC)
			ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

			_, err := rawDb.Exec(`DELETE FROM namespaces`)
			require.NoError(t, err)

			// Insert exactly 3 namespaces; since page size is 100, all should fit in one page
			_, err = rawDb.Exec(`
INSERT INTO namespaces
(path, depth, state, created_at, updated_at, deleted_at) VALUES
('root',       0, 'active', '2023-10-01 00:00:00', '2023-10-01 00:00:00', null),
('root.ns1',   1, 'active', '2023-10-02 00:00:00', '2023-10-02 00:00:00', null),
('root.ns2',   1, 'active', '2023-10-03 00:00:00', '2023-10-03 00:00:00', null)
`)
			require.NoError(t, err)

			var lastPageValues []bool
			err = db.EnumerateNamespaceEncryptionTargets(ctx,
				func(targets []NamespaceEncryptionTarget, lastPage bool) ([]NamespaceTargetDataEncryptionKeyUpdate, pagination.KeepGoing, error) {
					lastPageValues = append(lastPageValues, lastPage)
					return nil, pagination.Continue, nil
				},
			)
			require.NoError(t, err)
			require.Len(t, lastPageValues, 1)
			require.True(t, lastPageValues[0])
		})

		t.Run("paginates with an ordered keyset", func(t *testing.T) {
			_, db, _ := MustApplyBlankTestDbConfigRaw(t, nil)
			ctx := apctx.NewBuilderBackground().Build()

			for i := 0; i < 205; i++ {
				require.NoError(t, db.CreateNamespace(ctx, &Namespace{
					Path: fmt.Sprintf("root.keyset-%03d", i),
				}))
			}

			var paths []string
			var lastPageValues []bool
			err := db.EnumerateNamespaceEncryptionTargets(ctx,
				func(targets []NamespaceEncryptionTarget, lastPage bool) ([]NamespaceTargetDataEncryptionKeyUpdate, pagination.KeepGoing, error) {
					for _, target := range targets {
						paths = append(paths, target.Path)
					}
					lastPageValues = append(lastPageValues, lastPage)
					return nil, pagination.Continue, nil
				},
			)
			require.NoError(t, err)
			require.Len(t, paths, 206)
			require.Equal(t, []bool{false, false, true}, lastPageValues)
			require.Equal(t, "root", paths[0])
			require.Equal(t, "root.keyset-000", paths[1])
			require.Equal(t, "root.keyset-204", paths[len(paths)-1])
		})
	})

	t.Run("Labels", func(t *testing.T) {
		_, db, _ := MustApplyBlankTestDbConfigRaw(t, nil)
		now := time.Date(2023, 10, 15, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		// Seed data for Namespaces
		namespaces := []*Namespace{
			{
				Path:   "root.n1",
				State:  NamespaceStateActive,
				Labels: Labels{"type": "system"},
			},
			{
				Path:   "root.n2",
				State:  NamespaceStateActive,
				Labels: Labels{"type": "user", "active": "true"},
			},
			{
				Path:   "root.n3",
				State:  NamespaceStateActive,
				Labels: Labels{"type": "user", "active": "false"},
			},
		}

		for _, ns := range namespaces {
			require.NoError(t, db.CreateNamespace(ctx, ns))
		}

		t.Run("Namespace labels", func(t *testing.T) {
			pr := db.ListNamespacesBuilder().
				ForLabelSelector("type=user,active=true").
				FetchPage(ctx)
			require.NoError(t, pr.Error)
			require.Len(t, pr.Results, 1)
			require.Equal(t, "root.n2", pr.Results[0].Path)
		})
	})

	t.Run("CarryForwardOnCreate", func(t *testing.T) {
		_, db, _ := MustApplyBlankTestDbConfigRaw(t, nil)
		now := time.Date(2023, 10, 15, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		// Parent: root.foo with two user labels.
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path:   "root.foo",
			State:  NamespaceStateActive,
			Labels: Labels{"dog": "woof", "cat": "meow"},
		}))

		// Child: root.foo.bar with one new user label. It should carry
		// forward dog and cat from the parent under apxy/ns/, plus its own
		// pig user label, plus the apxy/ns/-/* self-implicit pointing at
		// root.foo.bar (which overrides any pass-through of root.foo's
		// self-implicit on the same keys).
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path:   "root.foo.bar",
			State:  NamespaceStateActive,
			Labels: Labels{"pig": "oink"},
		}))

		bar, err := db.GetNamespace(ctx, "root.foo.bar")
		require.NoError(t, err)

		// Own user label.
		require.Equal(t, "oink", bar.Labels["pig"])

		// Parent user labels carried forward under apxy/ns/.
		require.Equal(t, "woof", bar.Labels["apxy/ns/dog"])
		require.Equal(t, "meow", bar.Labels["apxy/ns/cat"])

		// Child's own self-implicit wins over the parent's pass-through.
		require.Equal(t, "root.foo.bar", bar.Labels["apxy/ns/-/id"])
		require.Equal(t, "bar", bar.Labels["apxy/ns/-/name"])
		require.Equal(t, "root.foo.bar", bar.Labels["apxy/ns/-/ns"])

		// And the parent's user labels did NOT silently leak into the
		// child's user portion.
		_, hasDog := bar.Labels["dog"]
		require.False(t, hasDog)
	})
}

func TestSetNamespaceEncryptionKeyIdAncestorValidation(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	now := time.Date(2024, time.January, 10, 12, 0, 0, 0, time.UTC)
	ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

	// Create namespace hierarchy: root -> root.parent -> root.parent.child -> root.parent.child.grandchild
	for _, path := range []string{"root.parent", "root.parent.child", "root.parent.child.grandchild", "root.sibling"} {
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path:  path,
			State: NamespaceStateActive,
		}))
	}

	// Create encryption keys in various namespaces
	ekRoot := &Key{
		Id:        apid.New(apid.PrefixKey),
		Namespace: "root",
		State:     KeyStateActive,
	}
	ekParent := &Key{
		Id:        apid.New(apid.PrefixKey),
		Namespace: "root.parent",
		State:     KeyStateActive,
	}
	ekChild := &Key{
		Id:        apid.New(apid.PrefixKey),
		Namespace: "root.parent.child",
		State:     KeyStateActive,
	}
	ekGrandchild := &Key{
		Id:        apid.New(apid.PrefixKey),
		Namespace: "root.parent.child.grandchild",
		State:     KeyStateActive,
	}
	ekSibling := &Key{
		Id:        apid.New(apid.PrefixKey),
		Namespace: "root.sibling",
		State:     KeyStateActive,
	}

	for _, ek := range []*Key{ekRoot, ekParent, ekChild, ekGrandchild, ekSibling} {
		require.NoError(t, db.CreateKey(ctx, ek))
	}

	t.Run("valid: key in ancestor namespace", func(t *testing.T) {
		// ekRoot is ancestor of root.parent.child
		ns, err := db.SetNamespaceKeyId(ctx, "root.parent.child", &ekRoot.Id)
		require.NoError(t, err)
		require.NotNil(t, ns)
		require.NotNil(t, ns.KeyId)
		require.Equal(t, ekRoot.Id, *ns.KeyId)

		// ekParent is also an ancestor of root.parent.child
		ns, err = db.SetNamespaceKeyId(ctx, "root.parent.child", &ekParent.Id)
		require.NoError(t, err)
		require.NotNil(t, ns)
		require.NotNil(t, ns.KeyId)
		require.Equal(t, ekParent.Id, *ns.KeyId)
	})

	t.Run("valid: key in same namespace", func(t *testing.T) {
		ns, err := db.SetNamespaceKeyId(ctx, "root.parent.child", &ekChild.Id)
		require.NoError(t, err)
		require.NotNil(t, ns)
		require.NotNil(t, ns.KeyId)
		require.Equal(t, ekChild.Id, *ns.KeyId)
	})

	t.Run("rejected: key in descendant namespace", func(t *testing.T) {
		_, err := db.SetNamespaceKeyId(ctx, "root.parent.child", &ekGrandchild.Id)
		require.Error(t, err)
		var httpErr *httperr.Error
		require.True(t, errors.As(err, &httpErr))
		require.Equal(t, http.StatusBadRequest, httpErr.Status)
	})

	t.Run("rejected: key in sibling namespace", func(t *testing.T) {
		_, err := db.SetNamespaceKeyId(ctx, "root.parent.child", &ekSibling.Id)
		require.Error(t, err)
		var httpErr *httperr.Error
		require.True(t, errors.As(err, &httpErr))
		require.Equal(t, http.StatusBadRequest, httpErr.Status)
	})

	t.Run("valid: key in root namespace", func(t *testing.T) {
		ns, err := db.SetNamespaceKeyId(ctx, "root", &ekRoot.Id)
		require.NoError(t, err)
		require.NotNil(t, ns)
		require.NotNil(t, ns.KeyId)
		require.Equal(t, ekRoot.Id, *ns.KeyId)
	})

	t.Run("valid: global key in root and descendant namespace", func(t *testing.T) {
		ns, err := db.SetNamespaceKeyId(ctx, "root", &GlobalKeyID)
		require.NoError(t, err)
		require.NotNil(t, ns)
		require.NotNil(t, ns.KeyId)
		require.Equal(t, GlobalKeyID, *ns.KeyId)

		ns, err = db.SetNamespaceKeyId(ctx, "root.parent.child", &GlobalKeyID)
		require.NoError(t, err)
		require.NotNil(t, ns)
		require.NotNil(t, ns.KeyId)
		require.Equal(t, GlobalKeyID, *ns.KeyId)
	})

	t.Run("clearing root namespace succeeds", func(t *testing.T) {
		ns, err := db.SetNamespaceKeyId(ctx, "root", nil)
		require.NoError(t, err)
		require.NotNil(t, ns)
		require.Nil(t, ns.KeyId)
	})

	t.Run("create validates key namespace", func(t *testing.T) {
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path:  "root.parent.created",
			State: NamespaceStateActive,
			KeyId: &ekParent.Id,
		}))

		created, err := db.GetNamespace(ctx, "root.parent.created")
		require.NoError(t, err)
		require.NotNil(t, created.KeyId)
		require.Equal(t, ekParent.Id, *created.KeyId)

		err = db.CreateNamespace(ctx, &Namespace{
			Path:  "root.parent.rejected",
			State: NamespaceStateActive,
			KeyId: &ekSibling.Id,
		})
		require.Error(t, err)
		var httpErr *httperr.Error
		require.True(t, errors.As(err, &httpErr))
		require.Equal(t, http.StatusBadRequest, httpErr.Status)
	})

	t.Run("clear encryption key succeeds", func(t *testing.T) {
		// First set a valid key
		_, err := db.SetNamespaceKeyId(ctx, "root.parent.child", &ekRoot.Id)
		require.NoError(t, err)

		// Clear it
		ns, err := db.SetNamespaceKeyId(ctx, "root.parent.child", nil)
		require.NoError(t, err)
		require.NotNil(t, ns)
		require.Nil(t, ns.KeyId)
	})
}

func TestValidateNamespaceKeyScope(t *testing.T) {
	_, db := MustApplyBlankTestDbConfig(t, nil)
	svc := db.(*service)
	now := time.Date(2024, time.January, 10, 12, 0, 0, 0, time.UTC)
	ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

	for _, path := range []string{"root.parent", "root.parent.child", "root.parent.child.grandchild", "root.sibling"} {
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path:  path,
			State: NamespaceStateActive,
		}))
	}

	rootKey := &Key{
		Id:        apid.New(apid.PrefixKey),
		Namespace: "root",
		State:     KeyStateActive,
	}
	parentKey := &Key{
		Id:        apid.New(apid.PrefixKey),
		Namespace: "root.parent",
		State:     KeyStateActive,
	}
	childKey := &Key{
		Id:        apid.New(apid.PrefixKey),
		Namespace: "root.parent.child",
		State:     KeyStateActive,
	}
	grandchildKey := &Key{
		Id:        apid.New(apid.PrefixKey),
		Namespace: "root.parent.child.grandchild",
		State:     KeyStateActive,
	}
	siblingKey := &Key{
		Id:        apid.New(apid.PrefixKey),
		Namespace: "root.sibling",
		State:     KeyStateActive,
	}

	for _, key := range []*Key{rootKey, parentKey, childKey, grandchildKey, siblingKey} {
		require.NoError(t, db.CreateKey(ctx, key))
	}

	tests := []struct {
		name           string
		targetPath     string
		keyID          apid.ID
		wantBadRequest bool
		wantNotFound   bool
	}{
		{
			name:       "root key can scope descendant",
			targetPath: "root.parent.child",
			keyID:      rootKey.Id,
		},
		{
			name:       "parent key can scope child",
			targetPath: "root.parent.child",
			keyID:      parentKey.Id,
		},
		{
			name:       "same namespace key can scope namespace",
			targetPath: "root.parent.child",
			keyID:      childKey.Id,
		},
		{
			name:       "global key can scope root",
			targetPath: "root",
			keyID:      GlobalKeyID,
		},
		{
			name:       "global key can scope descendant",
			targetPath: "root.parent.child",
			keyID:      GlobalKeyID,
		},
		{
			name:           "descendant key cannot scope ancestor",
			targetPath:     "root.parent.child",
			keyID:          grandchildKey.Id,
			wantBadRequest: true,
		},
		{
			name:           "sibling key cannot scope namespace",
			targetPath:     "root.parent.child",
			keyID:          siblingKey.Id,
			wantBadRequest: true,
		},
		{
			name:         "missing key returns not found",
			targetPath:   "root.parent.child",
			keyID:        apid.New(apid.PrefixKey),
			wantNotFound: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := svc.validateNamespaceKeyScope(ctx, svc.db, test.targetPath, test.keyID)
			if test.wantNotFound {
				require.ErrorIs(t, err, ErrNotFound)
				return
			}
			if test.wantBadRequest {
				require.Error(t, err)
				var httpErr *httperr.Error
				require.True(t, errors.As(err, &httpErr))
				require.Equal(t, http.StatusBadRequest, httpErr.Status)
				return
			}

			require.NoError(t, err)
		})
	}
}

func TestNamespaceLabelChangePropagation(t *testing.T) {
	// These tests exercise RefreshNamespaceLabelsCarryForward directly. In
	// production the asynq task scheduled by the core layer invokes it; we
	// drive it inline here to assert the propagation primitive itself.

	t.Run("Update propagates new user labels to descendants", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(2024, time.February, 1, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		// Tree:
		//   root.t      labels: {dog: woof}
		//   root.t.b    labels: {pig: oink}      child of root.t
		//   resources in root.t and root.t.b inherit accordingly.
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path: "root.t", State: NamespaceStateActive, Labels: Labels{"dog": "woof"},
		}))
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path: "root.t.b", State: NamespaceStateActive, Labels: Labels{"pig": "oink"},
		}))

		actorIn_t := apid.New(apid.PrefixActor)
		require.NoError(t, db.CreateActor(ctx, &Actor{
			Id: actorIn_t, ExternalId: "act-t", Namespace: "root.t",
		}))

		ekIn_b := apid.New(apid.PrefixKey)
		require.NoError(t, db.CreateKey(ctx, &Key{
			Id: ekIn_b, Namespace: "root.t.b", State: KeyStateActive,
		}))

		// Sanity: before the update, descendants reflect the original labels.
		a, err := db.GetActor(ctx, actorIn_t)
		require.NoError(t, err)
		require.Equal(t, "woof", a.Labels["apxy/ns/dog"])
		require.Equal(t, "t", a.Labels["apxy/ns/-/name"])
		ek, err := db.GetKey(ctx, ekIn_b)
		require.NoError(t, err)
		require.Equal(t, "woof", ek.Labels["apxy/ns/dog"])
		require.Equal(t, "oink", ek.Labels["apxy/ns/pig"])
		require.Equal(t, "b", ek.Labels["apxy/ns/-/name"])
		require.NotContains(t, ek.Labels, "apxy/ns/apxy/ns/-/name")

		// Replace root.t's labels — dog goes away, cow comes in.
		_, err = db.UpdateNamespaceLabels(ctx, "root.t", map[string]string{"cow": "moo"})
		require.NoError(t, err)
		// Background propagation would normally run here; drive it inline.
		require.NoError(t, db.RefreshNamespaceLabelsCarryForward(ctx, "root.t"))

		// Actor in root.t: should see cow, not dog.
		a, err = db.GetActor(ctx, actorIn_t)
		require.NoError(t, err)
		require.Equal(t, "moo", a.Labels["apxy/ns/cow"])
		_, hasDog := a.Labels["apxy/ns/dog"]
		require.False(t, hasDog, "stale apxy/ns/dog should be gone")

		// Encryption key in root.t.b: cow propagates through root.t.b's
		// chain (its own pig label + parent's cow). Old dog is gone.
		ek, err = db.GetKey(ctx, ekIn_b)
		require.NoError(t, err)
		require.Equal(t, "moo", ek.Labels["apxy/ns/cow"])
		require.Equal(t, "oink", ek.Labels["apxy/ns/pig"])
		_, hasDog = ek.Labels["apxy/ns/dog"]
		require.False(t, hasDog, "stale apxy/ns/dog should be gone")

		// The child namespace itself also reflects the change.
		ns, err := db.GetNamespace(ctx, "root.t.b")
		require.NoError(t, err)
		require.Equal(t, "moo", ns.Labels["apxy/ns/cow"])
		_, hasDog = ns.Labels["apxy/ns/dog"]
		require.False(t, hasDog)
	})

	t.Run("Put adds new label to descendants", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(2024, time.February, 1, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path: "root.put", State: NamespaceStateActive,
		}))

		actorID := apid.New(apid.PrefixActor)
		require.NoError(t, db.CreateActor(ctx, &Actor{
			Id: actorID, ExternalId: "act-put", Namespace: "root.put",
		}))

		_, err := db.PutNamespaceLabels(ctx, "root.put", map[string]string{"team": "platform"})
		require.NoError(t, err)
		require.NoError(t, db.RefreshNamespaceLabelsCarryForward(ctx, "root.put"))

		a, err := db.GetActor(ctx, actorID)
		require.NoError(t, err)
		require.Equal(t, "platform", a.Labels["apxy/ns/team"])
	})

	t.Run("Delete removes label from descendants", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(2024, time.February, 1, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path:   "root.del",
			State:  NamespaceStateActive,
			Labels: Labels{"team": "platform", "env": "prod"},
		}))

		actorID := apid.New(apid.PrefixActor)
		require.NoError(t, db.CreateActor(ctx, &Actor{
			Id: actorID, ExternalId: "act-del", Namespace: "root.del",
		}))

		_, err := db.DeleteNamespaceLabels(ctx, "root.del", []string{"team"})
		require.NoError(t, err)
		require.NoError(t, db.RefreshNamespaceLabelsCarryForward(ctx, "root.del"))

		a, err := db.GetActor(ctx, actorID)
		require.NoError(t, err)
		_, hasTeam := a.Labels["apxy/ns/team"]
		require.False(t, hasTeam, "deleted user label should propagate out")
		require.Equal(t, "prod", a.Labels["apxy/ns/env"])
	})
}

func TestConnectorLabelChangePropagation(t *testing.T) {
	// As above, exercises RefreshConnectionsForConnector directly.

	t.Run("Updating a draft cv refreshes connections that point at it", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(2024, time.February, 1, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path: "root.cv", State: NamespaceStateActive,
		}))

		cvID := apid.New(apid.PrefixConnector)
		require.NoError(t, db.UpsertConnectorGeneration(ctx, &ConnectorWithDefinition{
			Id:                  cvID,
			Name:                "drive",
			Generation:          1,
			Namespace:           "root.cv",
			GenerationState:     ConnectorGenerationStateDraft,
			Labels:              Labels{"type": "google-drive"},
			EncryptedDefinition: encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "d"},
		}))

		connID := apid.New(apid.PrefixConnection)
		require.NoError(t, db.CreateConnection(ctx, &Connection{
			Id:                  connID,
			Namespace:           "root.cv",
			ConnectorId:         cvID,
			ConnectorGeneration: 1,
			State:               ConnectionStateSetup,
		}))

		c, err := db.GetConnection(ctx, connID)
		require.NoError(t, err)
		require.Equal(t, "google-drive", c.Labels["apxy/cxr/type"])
		require.Equal(t, "drive", c.Labels["apxy/cxr/-/name"])

		// Re-upsert the draft cv with new user labels.
		require.NoError(t, db.UpsertConnectorGeneration(ctx, &ConnectorWithDefinition{
			Id:                  cvID,
			Generation:          1,
			Namespace:           "root.cv",
			GenerationState:     ConnectorGenerationStateDraft,
			Labels:              Labels{"type": "slack", "extra": "x"},
			EncryptedDefinition: encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "d2"},
		}))
		require.NoError(t, db.RefreshConnectionsForConnector(ctx, cvID))

		c, err = db.GetConnection(ctx, connID)
		require.NoError(t, err)
		require.Equal(t, "slack", c.Labels["apxy/cxr/type"])
		require.Equal(t, "x", c.Labels["apxy/cxr/extra"])

		require.NoError(t, db.UpdateConnectorName(ctx, cvID, "slack"))
		require.NoError(t, db.RefreshConnectionsForConnector(ctx, cvID))
		c, err = db.GetConnection(ctx, connID)
		require.NoError(t, err)
		require.Equal(t, "slack", c.Labels["apxy/cxr/-/name"])
	})
}

func TestReconcileCarryForwardLabels(t *testing.T) {
	t.Run("corrects drifted apxy labels and reports the count", func(t *testing.T) {
		_, db, rawDb := MustApplyBlankTestDbConfigRaw(t, nil)
		defer rawDb.Close()
		now := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		// Build a tree: namespace, cv, connection, ek, actor.
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path: "root.recon", State: NamespaceStateActive, Labels: Labels{"team": "platform"},
		}))
		cvID := apid.New(apid.PrefixConnector)
		require.NoError(t, db.UpsertConnectorGeneration(ctx, &ConnectorWithDefinition{
			Id: cvID, Name: "recon-connector", Generation: 1, Namespace: "root.recon",
			GenerationState: ConnectorGenerationStateDraft, Labels: Labels{"type": "google-drive"},
			EncryptedDefinition: encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "d"},
		}))
		connID := apid.New(apid.PrefixConnection)
		require.NoError(t, db.CreateConnection(ctx, &Connection{
			Id: connID, Namespace: "root.recon", ConnectorId: cvID, ConnectorGeneration: 1,
			State: ConnectionStateSetup,
		}))
		require.NoError(t, db.CreateKey(ctx, &Key{
			Id: apid.New(apid.PrefixKey), Namespace: "root.recon", State: KeyStateActive,
		}))
		require.NoError(t, db.CreateActor(ctx, &Actor{
			Id: apid.New(apid.PrefixActor), ExternalId: "act-recon", Namespace: "root.recon",
		}))

		// First run may fix any pre-existing drift (e.g. on the auto-created
		// root namespace from migrations). Drain it so we start clean.
		_, err := db.ReconcileCarryForwardLabels(ctx, testReconcileCheckpointer(db), 100, nil)
		require.NoError(t, err)
		fixed, err := db.ReconcileCarryForwardLabels(ctx, testReconcileCheckpointer(db), 100, nil)
		require.NoError(t, err)
		require.Equal(t, int64(0), fixed, "second run should be a no-op once everything is materialized")

		// Corrupt the connection's labels by writing a stale apxy/cxr/type.
		// Bypasses the DB write paths so the reconciler has work to do.
		_, err = rawDb.ExecContext(ctx, `UPDATE connections SET labels = $1 WHERE id = $2`,
			`{"apxy/cxr/type":"stale","apxy/cxn/-/id":"`+string(connID)+`","apxy/cxn/-/ns":"root.recon"}`, connID)
		require.NoError(t, err)

		fixed, err = db.ReconcileCarryForwardLabels(ctx, testReconcileCheckpointer(db), 100, nil)
		require.NoError(t, err)
		require.Equal(t, int64(1), fixed, "exactly the drifted connection row should be corrected")

		// Confirm the connection's apxy/cxr/type is back to what carry-forward dictates.
		c, err := db.GetConnection(ctx, connID)
		require.NoError(t, err)
		require.Equal(t, "google-drive", c.Labels["apxy/cxr/type"])
		require.Equal(t, "recon-connector", c.Labels["apxy/cxr/-/name"])
		require.Equal(t, connID.String(), c.Labels["apxy/cxn/-/name"])
		require.Equal(t, "recon", c.Labels["apxy/ns/-/name"])
	})

	t.Run("idempotent - subsequent runs after a clean pass find nothing", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path: "root.idem", State: NamespaceStateActive, Labels: Labels{"team": "platform"},
		}))
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{
			Path: "root.idem.child", State: NamespaceStateActive, Labels: Labels{"env": "prod"},
		}))

		// Drain any pre-existing drift on the auto-created root namespace.
		_, err := db.ReconcileCarryForwardLabels(ctx, testReconcileCheckpointer(db), 100, nil)
		require.NoError(t, err)

		fixed, err := db.ReconcileCarryForwardLabels(ctx, testReconcileCheckpointer(db), 100, nil)
		require.NoError(t, err)
		require.Equal(t, int64(0), fixed)
	})

	t.Run("rate limiter is consulted before each row", func(t *testing.T) {
		_, db := MustApplyBlankTestDbConfig(t, nil)
		now := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)
		ctx := apctx.NewBuilderBackground().WithClock(clock.NewFakeClock(now)).Build()

		// Seed a few rows so the limiter is consulted multiple times.
		for _, p := range []string{"root.rl1", "root.rl2", "root.rl3"} {
			require.NoError(t, db.CreateNamespace(ctx, &Namespace{Path: p, State: NamespaceStateActive}))
		}

		// Build a no-burst limiter that forbids any waits — Wait blocks
		// past the deadline so a context with a short deadline forces an
		// error. Use a context with a deadline already in the past to
		// guarantee the limiter rejects without needing real time.
		limited := rate.NewLimiter(rate.Every(time.Hour), 1)
		// Drain the burst so subsequent waits would block.
		require.NoError(t, limited.Wait(context.Background()))

		ctxWithDeadline, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer cancel()

		_, err := db.ReconcileCarryForwardLabels(ctxWithDeadline, testReconcileCheckpointer(db), 100, limited)
		require.Error(t, err, "a tripped limiter should propagate its error from the reconciler")
	})
}
