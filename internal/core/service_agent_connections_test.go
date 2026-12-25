package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/golang/mock/gomock"
	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/api"
	authschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/rmorlok/authproxy/internal/schema/common"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	"github.com/stretchr/testify/require"
)

// agentConnectionTestBuilder delivers controlled proxy candidate pages and
// verifies that the service requested a bounded, namespace-scoped scan.
type agentConnectionTestBuilder struct {
	database.ListConnectionsBuilder
	t       *testing.T
	pages   [][]database.Connection
	failure error
	limit   int32
	scopes  []string
}

// ForNamespaceMatchers records the expected necessary permission prefilter.
func (b *agentConnectionTestBuilder) ForNamespaceMatchers(scopes []string) database.ListConnectionsBuilder {
	b.scopes = scopes
	return b
}

// Limit records the requested internal candidate page size.
func (b *agentConnectionTestBuilder) Limit(limit int32) database.ListConnectionsBuilder {
	b.limit = limit
	return b
}

// Enumerate supplies each candidate batch until the visitor stops or fails.
func (b *agentConnectionTestBuilder) Enumerate(ctx context.Context, callback pagination.EnumerateCallback[database.Connection]) error {
	require.Equal(b.t, []string{"root.product.**"}, b.scopes)
	require.EqualValues(b.t, database.MaxToolCandidateLimit, b.limit)
	for _, page := range b.pages {
		next, err := callback(pagination.PageResult[database.Connection]{Results: page})
		if err != nil || next == pagination.Stop {
			return err
		}
	}
	return b.failure
}

// agentConnectionForTest assigns stable IDs independently of Tool IDs so that
// connection ordering cannot accidentally follow the Tool candidate order.
func agentConnectionForTest(sequence int, name common.ResourceName) database.Connection {
	return database.Connection{
		Id: apid.ID(fmt.Sprintf("cxn_%015d", sequence)), Namespace: "root.product.owner", Name: name,
		State:       database.ConnectionStateDisabled,
		Labels:      database.Labels{"private": "private-label-value"},
		Annotations: database.Annotations{"private": "private-annotation-value"},
	}
}

// agentConnectionToolForTest attaches a candidate and its later captured
// definition to the chosen connection, with independently ordered Tool IDs.
func agentConnectionToolForTest(f *toolAuthorizationFixture, sequence int, connection database.Connection, verbs ...string) toolSearchEntry {
	entry := newToolSearchEntry(f, sequence, "lookup", connection.State)
	entry.snapshot.Connection.Id = connection.Id
	entry.snapshot.Connection.Name = connection.Name
	entry.snapshot.Connection.Namespace = connection.Namespace
	entry.snapshot.Revision.ConnectionId = connection.Id
	entry.definition.Verbs = verbs
	entry.candidate.ConnectionId = connection.Id
	entry.candidate.ConnectionName = connection.Name
	entry.candidate.Namespace = connection.Namespace
	entry.candidate.Verbs = verbs
	return entry
}

// agentConnectionGrantForTest restricts one verb to the supplied connections.
func agentConnectionGrantForTest(verb string, connections ...database.Connection) authschema.Permission {
	grant := toolInvocationGrant(verb)[0]
	for _, connection := range connections {
		grant.ResourceIds = append(grant.ResourceIds, connection.Id.String())
	}
	return grant
}

// agentConnectionSummaryForTest projects the expected identity and independent
// proxy capability into the public representation.
func agentConnectionSummaryForTest(connection database.Connection, canProxy bool) api.AgentConnectionSummary {
	return api.NewAgentConnectionSummary(api.ToolConnectionIdentity{ID: connection.Id.String(), Name: string(connection.Name)}, canProxy)
}

// TestListAgentConnectionsAuthorization verifies the union of independently
// permitted proxy connections and connections with a shared Tool alias grant.
func TestListAgentConnectionsAuthorization(t *testing.T) {
	const read, lookup = "tool:calendar.read", "tool:calendar.lookup"
	f := newToolDescribeFixture(t, read, lookup)
	ctx := t.Context()
	proxyOnly := agentConnectionForTest(1, "proxy-only")
	toolOnly := agentConnectionForTest(2, "tool-only")
	denied := agentConnectionForTest(3, "denied-connection")
	both := agentConnectionForTest(4, "tool-and-proxy")
	disjoint := agentConnectionForTest(5, "disjoint-tool-aliases")

	// An actor grant and JWT grant must authorize the same verb and ID. The
	// JWT's extra grants cannot borrow different aliases or expand the actor.
	auth := toolInvocationAuth(
		[]authschema.Permission{
			agentConnectionGrantForTest(read, toolOnly, both, disjoint),
			agentConnectionGrantForTest("proxy", proxyOnly, both),
		},
		[]authschema.Permission{
			agentConnectionGrantForTest(read, toolOnly, both, denied),
			agentConnectionGrantForTest(lookup, disjoint),
			agentConnectionGrantForTest("proxy", proxyOnly, both, denied),
		},
	)

	// A proxy scan must continue past an entirely denied batch. Both allowed
	// proxy connections are disabled; lifecycle state does not alter grants.
	f.db.EXPECT().ListConnectionsBuilder().Return(&agentConnectionTestBuilder{
		t: t, pages: [][]database.Connection{{denied}, {proxyOnly, both}},
	})
	entries := []toolSearchEntry{
		agentConnectionToolForTest(f, 1, denied, read),
		agentConnectionToolForTest(f, 2, disjoint, read, lookup),
		agentConnectionToolForTest(f, 3, both, read),
		agentConnectionToolForTest(f, 4, toolOnly, read),
		agentConnectionToolForTest(f, 5, toolOnly, read),
	}
	f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", "proxy", lookup, read)).Return(database.ToolCandidatePage{
		Items: []database.ToolCandidate{entries[0].candidate, entries[1].candidate}, Cursor: "next-tool-batch",
	}, nil)
	f.db.EXPECT().ListToolCandidatesFromCursor(ctx, "next-tool-batch").Return(database.ToolCandidatePage{
		Items: []database.ToolCandidate{entries[2].candidate, entries[3].candidate, entries[4].candidate},
	}, nil)
	// Only permitted candidates can be captured. Disabled Tools still confer
	// visibility, and the strict mocks permit no connector or credential load.
	for i := 2; i < len(entries); i++ {
		expectToolSearchCapture(t, f, &entries[i], false)
	}

	page, err := f.service.ListAgentConnections(ctx, auth, api.AgentConnectionListQuery{})
	require.NoError(t, err)
	require.NoError(t, page.Validate())
	require.Equal(t, []api.AgentConnectionSummary{
		agentConnectionSummaryForTest(proxyOnly, true),
		agentConnectionSummaryForTest(toolOnly, false),
		agentConnectionSummaryForTest(both, true),
	}, page.Items)
	require.Empty(t, page.Metadata.Continue)
	require.Nil(t, page.Metadata.RemainingItemCount)

	// The public response carries only the minimal authorized identities.
	encoded, err := json.Marshal(page)
	require.NoError(t, err)
	for _, private := range []string{
		read, lookup, denied.Id.String(), disjoint.Id.String(), string(denied.Name), string(disjoint.Name),
		"connection-configuration", "connector-definition", "private-label-value", "private-annotation-value", "root.product.owner",
		`"state"`, `"labels"`, `"annotations"`, `"connectorId"`, `"credentials"`,
	} {
		require.NotContains(t, string(encoded), private)
	}
}

// TestListAgentConnectionsRequiresCurrentToolGrant ensures candidate metadata
// cannot confer visibility when the captured Tool changes or disappears.
func TestListAgentConnectionsRequiresCurrentToolGrant(t *testing.T) {
	const read = "tool:calendar.read"
	f := newToolDescribeFixture(t, read)
	ctx := t.Context()
	auth := toolInvocationAuth(toolInvocationGrant(read), toolInvocationGrant(read))
	entries := []toolSearchEntry{
		agentConnectionToolForTest(f, 1, agentConnectionForTest(1, "deleted-tool"), read),
		agentConnectionToolForTest(f, 2, agentConnectionForTest(2, "changed-revision"), read),
		agentConnectionToolForTest(f, 3, agentConnectionForTest(3, "changed-grant"), read),
		agentConnectionToolForTest(f, 4, agentConnectionForTest(4, "live-grant"), read),
	}

	// Tool-only grants cannot trigger proxy enumeration. Captures check both
	// the specific revision and the actual published alias permission.
	var candidates []database.ToolCandidate
	for _, entry := range entries {
		candidates = append(candidates, entry.candidate)
	}
	f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", read)).Return(database.ToolCandidatePage{Items: candidates}, nil)
	f.db.EXPECT().GetToolExecutionSnapshot(ctx, entries[0].candidate.Id).Return(nil, database.ErrNotFound)
	entries[1].snapshot.Revision.Revision++
	entries[2].definition.Verbs = []string{"tool:calendar.write"}
	for i := 1; i < len(entries); i++ {
		expectToolSearchCapture(t, f, &entries[i], false)
	}

	page, err := f.service.ListAgentConnections(ctx, auth, api.AgentConnectionListQuery{})
	require.NoError(t, err)
	require.NoError(t, page.Validate())
	require.Equal(t, []api.AgentConnectionSummary{agentConnectionSummaryForTest(entries[3].snapshot.Connection, false)}, page.Items)
}

// TestListAgentConnectionsPaginatesAuthorizedCatalog checks unique connection
// ordering, opaque continuation binding, and freshness on each page.
func TestListAgentConnectionsPaginatesAuthorizedCatalog(t *testing.T) {
	const read = "tool:calendar.read"
	f := newToolDescribeFixture(t, read)
	ctx := t.Context()
	firstConnection := agentConnectionForTest(1, "first")
	secondConnection := agentConnectionForTest(2, "second")
	thirdConnection := agentConnectionForTest(3, "third")
	deniedConnection := agentConnectionForTest(4, "denied")
	entries := []toolSearchEntry{
		agentConnectionToolForTest(f, 1, thirdConnection, read),
		agentConnectionToolForTest(f, 2, secondConnection, read),
		agentConnectionToolForTest(f, 3, thirdConnection, read),
		agentConnectionToolForTest(f, 4, deniedConnection, read),
	}
	auth := toolInvocationAuth(
		toolInvocationGrant(read, "proxy"),
		[]authschema.Permission{
			agentConnectionGrantForTest(read, secondConnection, thirdConnection),
			agentConnectionGrantForTest("proxy", firstConnection),
		},
	)
	cipher := pagination.NewRandomCursorEncryptor()

	// Each public page rescans current proxy and Tool evidence. Tools arrive
	// in ID order different from connection order, including a duplicate.
	expectScan := func() {
		f.db.EXPECT().ListConnectionsBuilder().Return(&agentConnectionTestBuilder{t: t, pages: [][]database.Connection{{firstConnection}}})
		candidates := make([]database.ToolCandidate, len(entries))
		for i := range entries {
			candidates[i] = entries[i].candidate
		}
		f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", "proxy", read)).Return(database.ToolCandidatePage{Items: candidates}, nil)
		for i := 0; i < 3; i++ {
			expectToolSearchCapture(t, f, &entries[i], false)
		}
	}
	expectScan()
	f.encrypt.EXPECT().EncryptGlobal(ctx, gomock.Any()).DoAndReturn(cipher.EncryptGlobal)
	query := api.AgentConnectionListQuery{Limit: util.ToPtr(2)}
	first, err := f.service.ListAgentConnections(ctx, auth, query)
	require.NoError(t, err)
	require.NoError(t, first.Validate())
	require.Equal(t, []api.AgentConnectionSummary{agentConnectionSummaryForTest(firstConnection, true), agentConnectionSummaryForTest(secondConnection, false)}, first.Items)
	require.NotEmpty(t, first.Metadata.Continue)
	require.Nil(t, first.Metadata.RemainingItemCount)
	query.Continue = first.Metadata.Continue

	// Changes to denied candidates must not invalidate an authorized cursor.
	entries[3].candidate.ActiveRevision++
	expectToolSearchCursorDecrypt(t, f, cipher, query.Continue)
	expectScan()
	last, err := f.service.ListAgentConnections(ctx, auth, query)
	require.NoError(t, err)
	require.NoError(t, last.Validate())
	require.Equal(t, []api.AgentConnectionSummary{agentConnectionSummaryForTest(thirdConnection, false)}, last.Items)
	require.Empty(t, last.Metadata.Continue)

	// The cursor is rejected for a different actor (invalid) or changed JWT
	// scope (stale) before any candidates are read.
	for _, tc := range []struct {
		name    string
		wantErr error
		change  func(*authcore.RequestAuth, *api.AgentConnectionListQuery)
	}{
		{"actor", ErrInvalidArgument, func(a *authcore.RequestAuth, _ *api.AgentConnectionListQuery) {
			a.GetActor().Id = apid.New(apid.PrefixActor)
		}},
		{"JWT", ErrStaleContinuation, func(a *authcore.RequestAuth, _ *api.AgentConnectionListQuery) {
			a.SetPermissions(nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actor := *auth.GetActor()
			changedAuth := authcore.NewAuthenticatedRequestAuthWithPermissions(&actor, auth.GetPermissions())
			changedQuery := query.WithDefaults()
			tc.change(changedAuth, &changedQuery)
			expectToolSearchCursorDecrypt(t, f, cipher, changedQuery.Continue)
			page, err := f.service.ListAgentConnections(ctx, changedAuth, changedQuery)
			require.ErrorIs(t, err, tc.wantErr)
			require.Nil(t, page)
		})
	}

	// Overriding limit on a continuation succeeds, and omitting limit defaults
	// back to the original page size encoded in the token.
	t.Run("limit override and default back", func(t *testing.T) {
		expectScan()
		f.encrypt.EXPECT().EncryptGlobal(ctx, gomock.Any()).DoAndReturn(cipher.EncryptGlobal)
		p1, err := f.service.ListAgentConnections(ctx, auth, api.AgentConnectionListQuery{Limit: util.ToPtr(1)})
		require.NoError(t, err)
		require.Len(t, p1.Items, 1)
		require.NotEmpty(t, p1.Metadata.Continue)

		// Override limit=2 on page 2 returns the remaining 2 connections.
		expectToolSearchCursorDecrypt(t, f, cipher, p1.Metadata.Continue)
		expectScan()
		p2Override, err := f.service.ListAgentConnections(ctx, auth, api.AgentConnectionListQuery{
			Limit:    util.ToPtr(2),
			Continue: p1.Metadata.Continue,
		})
		require.NoError(t, err)
		require.Equal(t, []api.AgentConnectionSummary{
			agentConnectionSummaryForTest(secondConnection, false),
			agentConnectionSummaryForTest(thirdConnection, false),
		}, p2Override.Items)
		require.Empty(t, p2Override.Metadata.Continue)

		// Omitting limit on page 2 defaults back to the original limit=1.
		expectToolSearchCursorDecrypt(t, f, cipher, p1.Metadata.Continue)
		expectScan()
		f.encrypt.EXPECT().EncryptGlobal(ctx, gomock.Any()).DoAndReturn(cipher.EncryptGlobal)
		p2Default, err := f.service.ListAgentConnections(ctx, auth, api.AgentConnectionListQuery{
			Continue: p1.Metadata.Continue,
		})
		require.NoError(t, err)
		require.Equal(t, []api.AgentConnectionSummary{agentConnectionSummaryForTest(secondConnection, false)}, p2Default.Items)
		require.NotEmpty(t, p2Default.Metadata.Continue)
	})

	// Renaming an already-emitted connection makes the continuation stale.
	firstConnection.Name = "renamed-first"
	expectToolSearchCursorDecrypt(t, f, cipher, query.Continue)
	expectScan()
	stale, err := f.service.ListAgentConnections(ctx, auth, query)
	require.ErrorIs(t, err, ErrStaleContinuation)
	require.Nil(t, stale)

	// Losing the only permitted Tool on an already-emitted connection also
	// makes the continuation stale, even when candidate metadata is unchanged.
	firstConnection.Name = "first"
	entries[1].definition.Verbs = []string{"tool:calendar.write"}
	expectToolSearchCursorDecrypt(t, f, cipher, query.Continue)
	expectScan()
	stale, err = f.service.ListAgentConnections(ctx, auth, query)
	require.ErrorIs(t, err, ErrStaleContinuation)
	require.Nil(t, stale)
}

// TestListAgentConnectionsHandlesEmptyScopeAndFailures verifies input rejection,
// an empty authorized page, and propagation of a failed candidate scan.
func TestListAgentConnectionsHandlesEmptyScopeAndFailures(t *testing.T) {
	t.Run("empty scope", func(t *testing.T) {
		f := newToolDescribeFixture(t, "tool:calendar.read")
		ctx := t.Context()
		auth := toolInvocationAuth(toolInvocationGrant("get"), nil)
		// Management grants do not grant proxy or a Tool alias. A SQL prefilter
		// can still look for a matching literal alias, returning nothing.
		f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", "get")).Return(database.ToolCandidatePage{}, nil)
		page, err := f.service.ListAgentConnections(ctx, auth, api.AgentConnectionListQuery{})
		require.NoError(t, err)
		require.NoError(t, page.Validate())
		require.NotNil(t, page.Items)
		require.Empty(t, page.Items)
		require.Empty(t, page.Metadata.Continue)
	})
	t.Run("invalid query", func(t *testing.T) {
		f := newToolDescribeFixture(t, "tool:calendar.read")
		auth := toolInvocationAuth(toolInvocationGrant("tool:calendar.read"), nil)
		for _, query := range []api.AgentConnectionListQuery{
			{Limit: util.ToPtr(0)}, {Limit: util.ToPtr(api.MaxAgentConnectionListLimit + 1)}, {Continue: "invalid-token"},
		} {
			// Validation happens before the service performs any SQL read.
			page, err := f.service.ListAgentConnections(t.Context(), auth, query)
			require.ErrorIs(t, err, ErrInvalidArgument)
			require.Nil(t, page)
		}
	})
	t.Run("proxy scan failure", func(t *testing.T) {
		f := newToolDescribeFixture(t, "tool:calendar.read")
		auth := toolInvocationAuth(toolInvocationGrant("proxy"), nil)
		failure := errors.New("database scan failed")
		f.db.EXPECT().ListConnectionsBuilder().Return(&agentConnectionTestBuilder{t: t, failure: failure})
		page, err := f.service.ListAgentConnections(t.Context(), auth, api.AgentConnectionListQuery{})
		require.ErrorIs(t, err, failure)
		require.Nil(t, page)
	})
}

// TestListAgentConnectionsGeneratedToolCatalog exercises real reconciliation,
// candidate scans, and cursor encryption on both supported database providers.
func TestListAgentConnectionsGeneratedToolCatalog(t *testing.T) {
	r := newToolSetReconcileTest(t)
	calendar := map[string]string{"provider": "calendar"}
	other := map[string]string{"provider": "crm"}
	toolOnly := r.connection(t, "root.team_a", "calendar", database.ConnectionStateConfigured, calendar)
	denied := r.connection(t, "root.team_a.sub", "hidden-calendar", database.ConnectionStateConfigured, calendar)
	proxyOnly := r.connection(t, "root.team_a", "crm", database.ConnectionStateDisabled, other)
	deleted := r.connection(t, "root.team_a", "deleted", database.ConnectionStateConfigured, other)
	for _, connection := range []*database.Connection{toolOnly, denied} {
		toolSetJavascriptConnector(t, r, connection, 1, "")
	}

	// Both matching connections install the same two generated Tools. The
	// other connections have no ToolSet binding, and one is soft-deleted.
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"), toolTemplate("create"))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	for _, connection := range []*database.Connection{toolOnly, denied} {
		binding, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.NoError(t, err)
		require.Len(t, r.generatedTools(t, binding), 2)
	}
	require.NoError(t, r.db.DeleteConnection(r.ctx, deleted.Id))
	require.NoError(t, r.db.SetConnectionState(r.ctx, toolOnly.Id, database.ConnectionStateDisabled))

	// The scoped request grants both generated aliases on one connection,
	// plus explicit proxy on the disabled and deleted connections.
	actor := append(authschema.PermissionsSingle("root.team_a.**", "connections", "tool:list"),
		authschema.PermissionsSingle("root.team_a.**", "connections", "tool:create")...)
	actor = append(actor, authschema.PermissionsSingle("root.team_a.**", "connections", "proxy")...)
	jwt := append(authschema.PermissionsSingleWithResourceIds("root.team_a.**", "connections", "tool:list", toolOnly.Id.String()),
		authschema.PermissionsSingleWithResourceIds("root.team_a.**", "connections", "tool:create", toolOnly.Id.String())...)
	jwt = append(jwt, authschema.PermissionsSingleWithResourceIds("root.team_a.**", "connections", "proxy", proxyOnly.Id.String(), deleted.Id.String())...)
	auth := toolInvocationAuth(actor, jwt)
	expected := []api.AgentConnectionSummary{agentConnectionSummaryForTest(*toolOnly, false), agentConnectionSummaryForTest(*proxyOnly, true)}
	slices.SortFunc(expected, func(a, b api.AgentConnectionSummary) int { return cmp.Compare(a.ID, b.ID) })

	// A one-item page emits a real cursor, despite the duplicate Tool grant.
	query := api.AgentConnectionListQuery{Limit: util.ToPtr(1)}
	first, err := r.service.ListAgentConnections(r.ctx, auth, query)
	require.NoError(t, err)
	require.NoError(t, first.Validate())
	require.Equal(t, expected[:1], first.Items)
	require.NotEmpty(t, first.Metadata.Continue)

	// An unauthorized connection rename cannot affect the permitted catalog.
	_, err = r.db.UpdateConnectionName(r.ctx, denied.Id, "renamed-hidden-calendar")
	require.NoError(t, err)
	query.Continue = first.Metadata.Continue
	last, err := r.service.ListAgentConnections(r.ctx, auth, query)
	require.NoError(t, err)
	require.NoError(t, last.Validate())
	require.Equal(t, expected[1:], last.Items)
	require.Empty(t, last.Metadata.Continue)
}
