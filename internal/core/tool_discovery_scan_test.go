package core

import (
	"context"
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	"github.com/stretchr/testify/require"
)

// newToolScanCandidate supplies a Tool with a known connection scope and aliases.
func newToolScanCandidate(namespace string, connectionID apid.ID, verbs ...string) database.ToolCandidate {
	return database.ToolCandidate{
		Id: apid.New(apid.PrefixTool), Namespace: namespace, ConnectionId: connectionID,
		Name: "lookup", ActiveRevision: 1, Description: "Read a calendar item.", Verbs: verbs,
	}
}

// toolScanQueryForTest describes the expected database prefilter for the
// product-scoped grants. The scan still needs to authorize individual rows.
func toolScanQueryForTest(selector string, verbs ...string) database.ToolCandidateQuery {
	return database.ToolCandidateQuery{
		NamespaceMatchers: []string{"root.product.**"}, LabelSelector: selector,
		AnyVerbs: verbs, Limit: database.MaxToolCandidateLimit,
	}
}

// TestWalkAuthorizedToolCandidatesContinuesAfterDeniedPage verifies the scan
// keeps its opaque continuation even if no item in a page passes authorization.
func TestWalkAuthorizedToolCandidatesContinuesAfterDeniedPage(t *testing.T) {
	const verb, selector = "tool:calendar.lookup", "env=production"
	ctx := t.Context()
	svc, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
	connectionID := apid.New(apid.PrefixConnection)
	actor := toolInvocationGrant(verb, "tool:calendar.write")
	token := toolInvocationGrant(verb)
	token[0].ResourceIds = []string{connectionID.String()}
	allowed := newToolScanCandidate("root.product.owner", connectionID, "tool:other", verb)
	first := database.ToolCandidatePage{
		Items: []database.ToolCandidate{
			newToolScanCandidate("root.product.owner", apid.New(apid.PrefixConnection), verb),
			newToolScanCandidate("root.other", connectionID, verb),
		},
		Cursor: "opaque/cursor+one=",
	}
	// The query narrows scope and verbs. The first page still has no usable rows.
	gomock.InOrder(
		db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest(selector, verb)).Return(first, nil),
		db.EXPECT().ListToolCandidatesFromCursor(ctx, first.Cursor).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{allowed}}, nil),
	)

	// Only the later authorized Tool reaches the visitor, with its metadata intact.
	var seen []database.ToolCandidate
	require.NoError(t, svc.walkAuthorizedToolCandidates(ctx, toolInvocationAuth(actor, token), selector, apid.Nil,
		func(candidate database.ToolCandidate) (pagination.KeepGoing, error) {
			seen = append(seen, candidate)
			return pagination.Continue, nil
		}))
	require.Equal(t, []database.ToolCandidate{allowed}, seen)
}

// TestWalkAuthorizedToolCandidatesRequiresOneSharedAlias verifies the actor
// and JWT must authorize the same candidate alias at the same connection.
func TestWalkAuthorizedToolCandidatesRequiresOneSharedAlias(t *testing.T) {
	const lookup, read = "tool:calendar.lookup", "tool:calendar.read"
	ctx := t.Context()
	svc, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
	connectionID, otherID := apid.New(apid.PrefixConnection), apid.New(apid.PrefixConnection)

	// The namespace prefilter sees both aliases in aggregate. On the candidate's
	// connection the actor has lookup and the JWT has read, with no shared alias.
	actor := append(toolInvocationGrant(lookup), toolInvocationGrant(read)...)
	actor[0].ResourceIds, actor[1].ResourceIds = []string{connectionID.String()}, []string{otherID.String()}
	token := append(toolInvocationGrant(read), toolInvocationGrant(lookup)...)
	token[0].ResourceIds, token[1].ResourceIds = []string{connectionID.String()}, []string{otherID.String()}
	candidate := newToolScanCandidate("root.product.owner", connectionID, lookup, read)
	db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", lookup, read)).
		Return(database.ToolCandidatePage{Items: []database.ToolCandidate{candidate}}, nil)

	visited := false
	require.NoError(t, svc.walkAuthorizedToolCandidates(ctx, toolInvocationAuth(actor, token), "", apid.Nil,
		func(database.ToolCandidate) (pagination.KeepGoing, error) {
			visited = true
			return pagination.Continue, nil
		}))
	require.False(t, visited)
}

// TestWalkAuthorizedToolCandidatesFindsShortChildNamespace checks that a
// restricted Tool grant reaches a one-character child of a wildcard scope.
func TestWalkAuthorizedToolCandidatesFindsShortChildNamespace(t *testing.T) {
	const verb = "tool:calendar.lookup"
	ctx := t.Context()
	svc, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
	actor, token := toolInvocationGrant(verb), toolInvocationGrant(verb)
	actor[0].Namespace, token[0].Namespace = "root.team.**", "root.team.a"
	candidate := newToolScanCandidate("root.team.a", apid.New(apid.PrefixConnection), verb)
	query := toolScanQueryForTest("", verb)
	query.NamespaceMatchers = []string{"root.team.a"}
	db.EXPECT().ListToolCandidates(ctx, query).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{candidate}}, nil)

	// The token's finite namespace continues to the per-connection ACL check.
	var seen []database.ToolCandidate
	require.NoError(t, svc.walkAuthorizedToolCandidates(ctx, toolInvocationAuth(actor, token), "", apid.Nil,
		func(candidate database.ToolCandidate) (pagination.KeepGoing, error) {
			seen = append(seen, candidate)
			return pagination.Continue, nil
		}))
	require.Equal(t, []database.ToolCandidate{candidate}, seen)
}

// TestWalkAuthorizedToolCandidatesWildcard omits the SQL alias prefilter when
// the effective permission includes a wildcard and still visits allowed aliases.
func TestWalkAuthorizedToolCandidatesWildcard(t *testing.T) {
	ctx := t.Context()
	svc, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
	grant := toolInvocationGrant("*")
	candidate := newToolScanCandidate("root.product.owner", apid.New(apid.PrefixConnection), "custom-calendar-operation")
	db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("")).
		Return(database.ToolCandidatePage{Items: []database.ToolCandidate{candidate}}, nil)

	// The Tool need not declare a literal wildcard alias for this grant to work.
	var seen []database.ToolCandidate
	require.NoError(t, svc.walkAuthorizedToolCandidates(ctx, toolInvocationAuth(grant, grant), "", apid.Nil,
		func(candidate database.ToolCandidate) (pagination.KeepGoing, error) {
			seen = append(seen, candidate)
			return pagination.Continue, nil
		}))
	require.Equal(t, []database.ToolCandidate{candidate}, seen)
}

// TestWalkAuthorizedToolCandidatesStops promptly ends the scan on a visitor
// decision, visitor failure or cancellation before visiting or fetching more.
func TestWalkAuthorizedToolCandidatesStops(t *testing.T) {
	const verb = "tool:calendar.lookup"
	visitorError := errors.New("visitor failed")
	for _, test := range []struct {
		name      string
		visit     func(context.CancelFunc) (pagination.KeepGoing, error)
		wantError error
	}{
		{"stop", func(context.CancelFunc) (pagination.KeepGoing, error) { return pagination.Stop, nil }, nil},
		{"visitor error", func(context.CancelFunc) (pagination.KeepGoing, error) { return pagination.Stop, visitorError }, visitorError},
		{"canceled", func(cancel context.CancelFunc) (pagination.KeepGoing, error) {
			cancel()
			return pagination.Continue, nil
		}, context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			svc, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
			connectionID := apid.New(apid.PrefixConnection)
			page := database.ToolCandidatePage{
				Items: []database.ToolCandidate{
					newToolScanCandidate("root.product.owner", connectionID, verb),
					newToolScanCandidate("root.product.owner", connectionID, verb),
				},
				Cursor: "not-consumed",
			}
			db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(page, nil)

			// Only one row is visited. The strict mock also forbids a follow-up read.
			visits := 0
			err := svc.walkAuthorizedToolCandidates(ctx, toolInvocationAuth(toolInvocationGrant(verb), nil), "", apid.Nil,
				func(database.ToolCandidate) (pagination.KeepGoing, error) {
					visits++
					return test.visit(cancel)
				})
			require.ErrorIs(t, err, test.wantError)
			require.Equal(t, 1, visits)
		})
	}
}
