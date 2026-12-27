package database

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/schema/common"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	"github.com/stretchr/testify/require"
)

// createToolCandidateForTest stores an independently named Tool with the same
// opaque definition as the fixture, optionally under another connection.
func createToolCandidateForTest(
	t *testing.T,
	ctx context.Context,
	db DB,
	base *Tool,
	definition *ToolRevision,
	connection *Connection,
	verbs []string,
	labels Labels,
) *Tool {
	t.Helper()
	tool := &Tool{
		Id:           apid.New(apid.PrefixTool),
		Namespace:    base.Namespace,
		ConnectionId: base.ConnectionId,
		Description:  base.Description,
		Verbs:        verbs,
		Labels:       labels,
	}
	if connection != nil {
		tool.Namespace, tool.ConnectionId = connection.Namespace, connection.Id
	}
	_, err := db.CreateStandaloneTool(ctx, tool, definition.EncryptedDefinition, definition.DefinitionDigest)
	require.NoError(t, err)
	return tool
}

// toolCandidateIDsForTest extracts result order without coupling assertions to
// unrelated fields in the candidate projection.
func toolCandidateIDsForTest(page ToolCandidatePage) []apid.ID {
	ids := make([]apid.ID, 0, len(page.Items))
	for _, item := range page.Items {
		ids = append(ids, item.Id)
	}
	return ids
}

// TestToolCandidatesPagination applies every filter before page boundaries and
// preserves an opaque continuation when previously returned rows change.
func TestToolCandidatesPagination(t *testing.T) {
	ctx, db, base, definition := standaloneToolForTest(t)
	require.NoError(t, db.CreateNamespace(ctx, &Namespace{Path: "root.outside"}))
	other := standaloneToolConnectionForTest(t, ctx, db, "root.outside")
	var candidates []*Tool
	// Numeric suffixes have the same ordering under both providers' collations.
	// Interleave each kind of nonmatch before valid rows to expose filters that
	// accidentally run after the query's limit.
	for index := range 12 {
		tool := &Tool{
			Id:           apid.ID(fmt.Sprintf("tol_%016d", index)),
			Namespace:    base.Namespace,
			ConnectionId: base.ConnectionId,
			Description:  base.Description,
			Verbs:        []string{"read"},
			Labels:       Labels{"eligible": "yes"},
		}
		if index == 0 || index == 4 || index == 6 {
			tool.Labels["eligible"] = "no"
		} else if index == 1 || index == 8 {
			tool.Namespace, tool.ConnectionId = other.Namespace, other.Id
		} else if index == 2 || index == 10 {
			tool.Verbs = []string{"write"}
		}
		_, err := db.CreateStandaloneTool(ctx, tool, definition.EncryptedDefinition, definition.DefinitionDigest)
		require.NoError(t, err)
		candidates = append(candidates, tool)
	}
	query := ToolCandidateQuery{NamespaceMatchers: []string{base.Namespace}, LabelSelector: "eligible=yes", AnyVerbs: []string{"read"}, Limit: 2}
	first, err := db.ListToolCandidates(ctx, query)
	require.NoError(t, err)
	require.Equal(t, []apid.ID{candidates[3].Id, candidates[5].Id}, toolCandidateIDsForTest(first))
	require.NotEmpty(t, first.Cursor)
	second, err := db.ListToolCandidatesFromCursor(ctx, first.Cursor)
	require.NoError(t, err)
	require.Equal(t, []apid.ID{candidates[7].Id, candidates[9].Id}, toolCandidateIDsForTest(second))
	require.NotEmpty(t, second.Cursor)
	last, err := db.ListToolCandidatesFromCursor(ctx, second.Cursor)
	require.NoError(t, err)
	require.Equal(t, []apid.ID{candidates[11].Id}, toolCandidateIDsForTest(last))
	require.Empty(t, last.Cursor)
	allQuery := query
	allQuery.Limit = MaxToolCandidateLimit
	all, err := db.ListToolCandidates(ctx, allQuery)
	require.NoError(t, err)
	traversed := append(toolCandidateIDsForTest(first), toolCandidateIDsForTest(second)...)
	traversed = append(traversed, toolCandidateIDsForTest(last)...)
	require.Equal(t, toolCandidateIDsForTest(all), traversed)
	require.Empty(t, all.Cursor)

	candidates[3].Name = "renamed-before-cursor"
	_, err = db.UpdateStandaloneTool(ctx, candidates[3], 1, definition.EncryptedDefinition, definition.DefinitionDigest)
	require.NoError(t, err)
	require.NoError(t, db.DeleteStandaloneTool(ctx, candidates[5].Id, 1))
	require.NoError(t, db.DeleteStandaloneTool(ctx, candidates[11].Id, 1))
	exact, err := db.ListToolCandidatesFromCursor(ctx, first.Cursor)
	require.NoError(t, err)
	require.Equal(t, []apid.ID{candidates[7].Id, candidates[9].Id}, toolCandidateIDsForTest(exact))
	require.Empty(t, exact.Cursor, "a full final page has no continuation")
	empty, err := db.ListToolCandidatesFromCursor(ctx, second.Cursor)
	require.NoError(t, err)
	require.Empty(t, empty.Items)
	require.Empty(t, empty.Cursor)
}

// TestToolCandidatesNamespaceAndLabels combines exact and descendant scopes
// without prefix leakage, then selects an actual inherited connection identity.
func TestToolCandidatesNamespaceAndLabels(t *testing.T) {
	ctx, db, base, definition := standaloneToolForTest(t)
	byNamespace := map[string]apid.ID{base.Namespace: base.Id}
	for _, path := range []string{"root.owner.child", "root.ownerish", "root.other", "root.user_1", "root.user_1.child", "root.userA1.child", "root.USER_1.child", "root.user_10"} {
		require.NoError(t, db.EnsureNamespaceByPath(ctx, path))
		connection := standaloneToolConnectionForTest(t, ctx, db, path)
		tool := createToolCandidateForTest(t, ctx, db, base, definition, connection, base.Verbs, nil)
		byNamespace[path] = tool.Id
	}
	for _, test := range []struct {
		matchers []string
		want     []apid.ID
	}{
		{nil, nil}, {[]string{}, nil},
		{[]string{"root.owner"}, []apid.ID{base.Id}},
		{[]string{"root.owner.**"}, []apid.ID{base.Id, byNamespace["root.owner.child"]}},
		{[]string{"root.user_1.**"}, []apid.ID{byNamespace["root.user_1"], byNamespace["root.user_1.child"]}},
		{[]string{"root.owner.**", "root.owner", "root.other"}, []apid.ID{base.Id, byNamespace["root.owner.child"], byNamespace["root.other"]}},
	} {
		page, err := db.ListToolCandidates(ctx, ToolCandidateQuery{NamespaceMatchers: test.matchers, Limit: 10})
		require.NoError(t, err)
		require.ElementsMatch(t, test.want, toolCandidateIDsForTest(page))
		require.Empty(t, page.Cursor)
	}
	for _, selector := range []string{
		"apxy/cxn/-/id=" + base.ConnectionId.String(),
		"apxy/cxn/-/id==" + base.ConnectionId.String() + ",apxy/tol/-/id,!missing",
	} {
		page, err := db.ListToolCandidates(ctx, ToolCandidateQuery{NamespaceMatchers: []string{"root.**"}, LabelSelector: selector, Limit: 1})
		require.NoError(t, err)
		require.Equal(t, []apid.ID{base.Id}, toolCandidateIDsForTest(page))
		require.Empty(t, page.Cursor)
	}
}

// TestToolCandidatesExactVerbs treats permission aliases as literal strings,
// returns a Tool once for overlapping aliases, and reads replacement aliases.
func TestToolCandidatesExactVerbs(t *testing.T) {
	ctx, db, base, definition := standaloneToolForTest(t)
	verbs := []string{"Read", "read:item", "a'b", "50%_done", "read details", "*", `quote"slash\`}
	tool := createToolCandidateForTest(t, ctx, db, base, definition, nil, verbs, Labels{"eligible": "yes"})
	decoy := createToolCandidateForTest(t, ctx, db, base, definition, nil, []string{"read", "readXitem", "ab", "50XXdone", "read  details", "anything", "quoteslash"}, Labels{"eligible": "yes"})
	query := ToolCandidateQuery{NamespaceMatchers: []string{base.Namespace}, LabelSelector: "eligible=yes", Limit: 10}
	for _, verb := range verbs {
		query.AnyVerbs = []string{verb}
		page, err := db.ListToolCandidates(ctx, query)
		require.NoError(t, err, verb)
		require.Equal(t, []apid.ID{tool.Id}, toolCandidateIDsForTest(page), verb)
	}
	query.AnyVerbs = []string{"Read", "Read", "read:item"}
	page, err := db.ListToolCandidates(ctx, query)
	require.NoError(t, err)
	require.Equal(t, []apid.ID{tool.Id}, toolCandidateIDsForTest(page))
	query.AnyVerbs = nil
	query.Limit = 1
	page, err = db.ListToolCandidates(ctx, query)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NotEmpty(t, page.Cursor)
	next, err := db.ListToolCandidatesFromCursor(ctx, page.Cursor)
	require.NoError(t, err)
	require.Empty(t, next.Cursor)
	require.ElementsMatch(t, []apid.ID{tool.Id, decoy.Id}, append(toolCandidateIDsForTest(page), toolCandidateIDsForTest(next)...))
	query.Limit = 10
	query.AnyVerbs = []string{}
	page, err = db.ListToolCandidates(ctx, query)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	tool.Verbs, tool.Description = []string{"replacement"}, "Updated operation"
	_, err = db.UpdateStandaloneTool(ctx, tool, 1, definition.EncryptedDefinition, definition.DefinitionDigest)
	require.NoError(t, err)
	query.AnyVerbs = verbs
	page, err = db.ListToolCandidates(ctx, query)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	query.AnyVerbs = tool.Verbs
	page, err = db.ListToolCandidates(ctx, query)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, uint64(2), page.Items[0].ActiveRevision)
	require.Equal(t, tool.Description, page.Items[0].Description)
}

// TestToolCandidatesLiveness excludes retained or incomplete storage rows while
// leaving connection readiness decisions to the caller.
func TestToolCandidatesLiveness(t *testing.T) {
	ctx, db, base, definition := standaloneToolForTest(t)
	s := db.(*service)
	for index, change := range []func(*Tool, *Connection) sq.UpdateBuilder{
		func(v *Tool, _ *Connection) sq.UpdateBuilder {
			return s.sq.Update(ToolsTable).Set("deleted_at", apctx.GetClock(ctx).Now()).Where(sq.Eq{"id": v.Id})
		},
		func(_ *Tool, c *Connection) sq.UpdateBuilder {
			return s.sq.Update(ConnectionsTable).Set("deleted_at", apctx.GetClock(ctx).Now()).Where(sq.Eq{"id": c.Id})
		},
		func(v *Tool, _ *Connection) sq.UpdateBuilder {
			return s.sq.Update(NamespacesTable).Set("deleted_at", apctx.GetClock(ctx).Now()).Where(sq.Eq{"path": v.Namespace})
		},
		func(v *Tool, _ *Connection) sq.UpdateBuilder {
			return s.sq.Update(ToolRevisionsTable).Set("deleted_at", apctx.GetClock(ctx).Now()).Where(sq.Eq{"tool_id": v.Id})
		},
		func(v *Tool, _ *Connection) sq.UpdateBuilder {
			return s.sq.Update(ToolRevisionsTable).Set("connection_id", base.ConnectionId).Where(sq.Eq{"tool_id": v.Id})
		},
		func(_ *Tool, c *Connection) sq.UpdateBuilder {
			return s.sq.Update(ConnectionsTable).Set("namespace", "root").Where(sq.Eq{"id": c.Id})
		},
		func(v *Tool, _ *Connection) sq.UpdateBuilder {
			return s.sq.Update(ToolsTable).Set("description", "").Where(sq.Eq{"id": v.Id})
		},
		func(v *Tool, _ *Connection) sq.UpdateBuilder {
			return s.sq.Update(ToolsTable).Set("verbs", nil).Where(sq.Eq{"id": v.Id})
		},
		func(v *Tool, _ *Connection) sq.UpdateBuilder {
			return s.sq.Update(ToolsTable).Set("verbs", "[]").Where(sq.Eq{"id": v.Id})
		},
	} {
		path := fmt.Sprintf("root.case-%d", index)
		require.NoError(t, db.CreateNamespace(ctx, &Namespace{Path: path}))
		connection := standaloneToolConnectionForTest(t, ctx, db, path)
		tool := createToolCandidateForTest(t, ctx, db, base, definition, connection, base.Verbs, nil)
		_, err := change(tool, connection).RunWith(s.db).ExecContext(ctx)
		require.NoError(t, err)
	}
	for _, state := range []ConnectionState{ConnectionStateSetup, ConnectionStateDisabled, ConnectionStateDisconnecting, ConnectionStateDisconnected} {
		require.NoError(t, db.SetConnectionState(ctx, base.ConnectionId, state))
		page, err := db.ListToolCandidates(ctx, ToolCandidateQuery{NamespaceMatchers: []string{"root.**"}, Limit: 1})
		require.NoError(t, err)
		require.Equal(t, []apid.ID{base.Id}, toolCandidateIDsForTest(page), state)
		require.Equal(t, state, page.Items[0].ConnectionState)
		require.Empty(t, page.Cursor, state)
	}
}

// TestToolCandidatesCurrentConnectionMetadata returns separate current parent
// labels and names, and caller mutations cannot change stored or later results.
func TestToolCandidatesCurrentConnectionMetadata(t *testing.T) {
	ctx, db, tool, definition := standaloneToolForTest(t)
	tool.Name = "lookup"
	tool.Labels = Labels{"purpose": "lookup"}
	_, err := db.UpdateStandaloneTool(ctx, tool, 1, definition.EncryptedDefinition, definition.DefinitionDigest)
	require.NoError(t, err)
	connection, err := db.UpdateConnectionName(ctx, tool.ConnectionId, common.ResourceName("renamed-parent"))
	require.NoError(t, err)
	connection, err = db.UpdateConnectionLabels(ctx, tool.ConnectionId, map[string]string{"team": "current"})
	require.NoError(t, err)
	// Discovery does not hydrate encrypted source. Make it unreadable by the
	// encrypted-field scanner to catch accidental full revision hydration.
	s := db.(*service)
	_, err = s.sq.Update(ToolRevisionsTable).Set("encrypted_definition", `"not an encrypted field"`).
		Where(sq.Eq{"tool_id": tool.Id}).RunWith(s.db).ExecContext(ctx)
	require.NoError(t, err)
	query := ToolCandidateQuery{NamespaceMatchers: []string{tool.Namespace}, Limit: 10}
	page, err := db.ListToolCandidates(ctx, query)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	item := page.Items[0]
	require.Equal(t, tool.Id, item.Id)
	require.Equal(t, tool.Namespace, item.Namespace)
	require.Equal(t, tool.Name, item.Name)
	require.Equal(t, connection.Id, item.ConnectionId)
	require.Equal(t, connection.Name, item.ConnectionName)
	require.Equal(t, connection.State, item.ConnectionState)
	require.Equal(t, connection.ConnectorId, item.ConnectorId)
	require.Equal(t, connection.ConnectorGeneration, item.ConnectorGeneration)
	require.Nil(t, item.SourceGeneration)
	require.Equal(t, tool.Labels, item.Labels)
	require.Equal(t, connection.Labels, item.ConnectionLabels)
	item.Labels["purpose"], item.ConnectionLabels["team"], item.Verbs[0] = "changed", "changed", "changed"
	again, err := db.ListToolCandidates(ctx, query)
	require.NoError(t, err)
	require.Equal(t, tool.Labels, again.Items[0].Labels)
	require.Equal(t, connection.Labels, again.Items[0].ConnectionLabels)
	require.Equal(t, tool.Verbs, again.Items[0].Verbs)
}

// TestToolCandidatesAndExecutionSnapshotTimestamps verifies both discovery
// reads preserve the logical Tool's timestamps, including metadata-only updates.
func TestToolCandidatesAndExecutionSnapshotTimestamps(t *testing.T) {
	f := newToolExecutionSnapshotFixture(t)
	query := ToolCandidateQuery{NamespaceMatchers: []string{f.tool.Namespace}, Limit: 10}
	createdAt, firstUpdatedAt := f.tool.CreatedAt, f.tool.UpdatedAt
	first, err := f.db.ListToolCandidates(f.ctx, query)
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	firstSnapshot, err := f.db.GetToolExecutionSnapshot(f.ctx, f.tool.Id)
	require.NoError(t, err)
	require.True(t, createdAt.Equal(first.Items[0].CreatedAt))
	require.True(t, firstUpdatedAt.Equal(first.Items[0].UpdatedAt))
	require.True(t, createdAt.Equal(firstSnapshot.ToolCreatedAt))
	require.True(t, firstUpdatedAt.Equal(firstSnapshot.ToolUpdatedAt))

	// Update the Tool at a distinct instant with sub-microsecond clock digits.
	// Compare with the returned and persisted timestamps across both providers.
	updatedAt := apctx.GetClock(f.ctx).Now().Add(time.Hour)
	updatedCtx := apctx.WithFixedClock(f.ctx, updatedAt)
	f.tool.Name = "renamed-lookup"
	written, err := f.db.UpdateStandaloneTool(updatedCtx, f.tool, 1, f.revision.EncryptedDefinition, f.revision.DefinitionDigest)
	require.NoError(t, err)
	second, err := f.db.ListToolCandidates(updatedCtx, query)
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	secondSnapshot, err := f.db.GetToolExecutionSnapshot(updatedCtx, f.tool.Id)
	require.NoError(t, err)
	require.True(t, f.tool.CreatedAt.Equal(second.Items[0].CreatedAt))
	require.True(t, f.tool.UpdatedAt.Equal(second.Items[0].UpdatedAt))
	require.True(t, f.tool.CreatedAt.Equal(secondSnapshot.ToolCreatedAt))
	require.True(t, written.CreatedAt.Equal(secondSnapshot.ToolUpdatedAt))
	require.True(t, second.Items[0].UpdatedAt.After(first.Items[0].UpdatedAt))

	// Reconcile inherited labels without replacing the active Tool revision.
	// Logical updatedAt advances while revision creation time stays unchanged.
	repairedCtx := apctx.WithFixedClock(f.ctx, updatedAt.Add(time.Hour))
	_, err = f.db.UpdateConnectionLabels(repairedCtx, f.connection.Id, map[string]string{"tenant": "second"})
	require.NoError(t, err)
	changed, err := f.db.(*service).recomputeToolLabelsTx(repairedCtx, f.tool.Id)
	require.NoError(t, err)
	require.True(t, changed)
	stored, err := f.db.GetTool(repairedCtx, f.tool.Id)
	require.NoError(t, err)
	last, err := f.db.ListToolCandidates(repairedCtx, query)
	require.NoError(t, err)
	require.Len(t, last.Items, 1)
	lastSnapshot, err := f.db.GetToolExecutionSnapshot(repairedCtx, f.tool.Id)
	require.NoError(t, err)
	require.Equal(t, "second", last.Items[0].Labels["apxy/cxn/tenant"])
	require.Equal(t, "second", lastSnapshot.ToolLabels["apxy/cxn/tenant"])
	require.Equal(t, written.Revision, last.Items[0].ActiveRevision)
	require.Equal(t, written.Revision, lastSnapshot.Revision.Revision)
	require.True(t, createdAt.Equal(last.Items[0].CreatedAt))
	require.True(t, createdAt.Equal(lastSnapshot.ToolCreatedAt))
	require.True(t, stored.UpdatedAt.Equal(last.Items[0].UpdatedAt))
	require.True(t, stored.UpdatedAt.Equal(lastSnapshot.ToolUpdatedAt))
	require.True(t, written.CreatedAt.Equal(lastSnapshot.Revision.CreatedAt))
	require.True(t, lastSnapshot.ToolUpdatedAt.After(lastSnapshot.Revision.CreatedAt))

	// Earlier candidate and snapshot captures retain their original timestamps.
	require.True(t, firstUpdatedAt.Equal(first.Items[0].UpdatedAt))
	require.True(t, firstUpdatedAt.Equal(firstSnapshot.ToolUpdatedAt))
	require.True(t, written.CreatedAt.Equal(second.Items[0].UpdatedAt))
	require.True(t, written.CreatedAt.Equal(secondSnapshot.ToolUpdatedAt))
}

// TestToolCandidatesConnectionPin captures the connection's actual generation
// independently of the connector's primary, and reflects a connection migration
// without rewriting the Tool's definition or prior candidate metadata.
func TestToolCandidatesConnectionPin(t *testing.T) {
	f := newToolExecutionSnapshotFixture(t)
	query := ToolCandidateQuery{NamespaceMatchers: []string{f.tool.Namespace}, Limit: 10}
	first, err := f.db.ListToolCandidates(f.ctx, query)
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.Equal(t, f.connector.Id, first.Items[0].ConnectorId)
	require.Equal(t, uint64(1), first.Items[0].ConnectorGeneration)
	require.Equal(t, ConnectionStateConfigured, first.Items[0].ConnectionState)

	// Promotion changes the primary without migrating existing connections.
	next := testConnectorWithDefinition(f.connector.Id, f.connector.Namespace, f.connector.Name, 2)
	next.GenerationState = ConnectorGenerationStatePrimary
	require.NoError(t, f.db.UpsertConnectorGeneration(f.ctx, next))
	pinned, err := f.db.ListToolCandidates(f.ctx, query)
	require.NoError(t, err)
	require.Len(t, pinned.Items, 1)
	require.Equal(t, uint64(1), pinned.Items[0].ConnectorGeneration)

	// Migrating the connection and changing its state are visible to later scans.
	_, err = f.db.UpdateConnectionForGenerationMigration(f.ctx, ConnectionGenerationMigrationUpdate{
		Id: f.connection.Id, ConnectorId: next.Id, ConnectorGeneration: 2,
		EncryptedConfiguration: f.connection.EncryptedConfiguration,
	})
	require.NoError(t, err)
	require.NoError(t, f.db.SetConnectionState(f.ctx, f.connection.Id, ConnectionStateDisabled))
	current, err := f.db.ListToolCandidates(f.ctx, query)
	require.NoError(t, err)
	require.Len(t, current.Items, 1)
	require.Equal(t, f.tool.Id, current.Items[0].Id)
	require.Equal(t, f.tool.ActiveRevision, current.Items[0].ActiveRevision)
	require.Equal(t, next.Id, current.Items[0].ConnectorId)
	require.Equal(t, uint64(2), current.Items[0].ConnectorGeneration)
	require.Equal(t, ConnectionStateDisabled, current.Items[0].ConnectionState)
	require.Equal(t, uint64(1), first.Items[0].ConnectorGeneration)
	require.Equal(t, ConnectionStateConfigured, first.Items[0].ConnectionState)
}

// TestToolCandidatesToolSetFilter reads installed ownership independently of
// labels and preserves the selected owner throughout paginated traversal.
func TestToolCandidatesToolSetFilter(t *testing.T) {
	f := explicitInventoryForTest(t, 2)
	first := &f.request.Tools[0]
	second := &f.request.Tools[1]
	// Interleave nonmatching rows with matching ones using fixed numeric IDs.
	first.Tool.Id = "tol_0000000000000002"
	second.Tool.Id = "tol_0000000000000004"
	first.Tool.Annotations[toolschema.SearchKeywordsAnnotation] = "meeting agenda"
	_, err := f.db.InstallExplicitToolSetInventory(f.ctx, f.request)
	require.NoError(t, err)

	standalone := &Tool{
		Id:           "tol_0000000000000001",
		Namespace:    f.connection.Namespace,
		ConnectionId: f.connection.Id,
		Description:  first.Tool.Description,
		Verbs:        first.Tool.Verbs,
		Labels:       Labels{"apxy/tls/-/id": f.toolSet.Id.String()},
	}
	_, err = f.db.CreateStandaloneTool(f.ctx, standalone, first.EncryptedDefinition, first.DefinitionDigest)
	require.NoError(t, err)

	// Another ToolSet installed on the same connection owns a distinct Tool.
	other := toolSetForDatabaseTest(f.toolSet.Namespace, "other-tools")
	require.NoError(t, f.db.CreateToolSet(f.ctx, other))
	generation, err := f.db.CreateToolSetGeneration(f.ctx, other.Id, first.EncryptedDefinition)
	require.NoError(t, err)
	_, err = f.db.PublishToolSetGeneration(f.ctx, other.Id, generation.Generation, generation.Revision)
	require.NoError(t, err)
	binding, err := f.db.CreateToolSetBinding(f.ctx, other.Id, f.connection.Id, other.SelectorRevision)
	require.NoError(t, err)
	otherTool := *first
	otherTool.Tool = copyToolMetadataForTest(&first.Tool)
	otherTool.Tool.Id = "tol_0000000000000003"
	otherTool.Tool.BindingId = binding.Id
	_, err = f.db.InstallExplicitToolSetInventory(f.ctx, ToolSetInventoryInstall{
		BindingId: binding.Id, ExpectedEpoch: binding.Epoch, ExpectedSelectorRevision: other.SelectorRevision,
		Generation: generation.Generation, Tools: []PreparedToolSetTool{otherTool},
	})
	require.NoError(t, err)

	// Unfiltered metadata carries the actual owner for generated Tools only.
	query := ToolCandidateQuery{NamespaceMatchers: []string{f.connection.Namespace}, Limit: 10}
	all, err := f.db.ListToolCandidates(f.ctx, query)
	require.NoError(t, err)
	require.Equal(t, []apid.ID{standalone.Id, first.Tool.Id, otherTool.Tool.Id, second.Tool.Id}, toolCandidateIDsForTest(all))
	require.Equal(t, apid.Nil, all.Items[0].ToolSetId)
	require.Equal(t, f.toolSet.Id, all.Items[1].ToolSetId)
	require.Equal(t, other.Id, all.Items[2].ToolSetId)
	require.Equal(t, f.toolSet.Id, all.Items[3].ToolSetId)
	require.Nil(t, all.Items[0].SourceGeneration)
	for _, item := range []ToolCandidate{all.Items[1], all.Items[3]} {
		require.NotNil(t, item.SourceGeneration)
		require.Equal(t, f.request.Generation, *item.SourceGeneration)
	}
	require.NotNil(t, all.Items[2].SourceGeneration)
	require.Equal(t, generation.Generation, *all.Items[2].SourceGeneration)
	require.Equal(t, "meeting agenda", all.Items[1].Keywords)
	require.Empty(t, all.Items[3].Keywords)

	// The filter intersects other criteria and remains in the opaque cursor.
	query.ToolSetId, query.Limit = f.toolSet.Id, 1
	query.LabelSelector, query.AnyVerbs = "apxy/cxn/-/id="+f.connection.Id.String(), []string{"read"}
	page, err := f.db.ListToolCandidates(f.ctx, query)
	require.NoError(t, err)
	require.Equal(t, []apid.ID{first.Tool.Id}, toolCandidateIDsForTest(page))
	require.NotEmpty(t, page.Cursor)
	next, err := f.db.ListToolCandidatesFromCursor(f.ctx, page.Cursor)
	require.NoError(t, err)
	require.Equal(t, []apid.ID{second.Tool.Id}, toolCandidateIDsForTest(next))
	require.Empty(t, next.Cursor)

	query.ToolSetId = other.Id
	page, err = f.db.ListToolCandidates(f.ctx, query)
	require.NoError(t, err)
	require.Equal(t, []apid.ID{otherTool.Tool.Id}, toolCandidateIDsForTest(page))
	require.Empty(t, page.Cursor)
	query.ToolSetId = apid.New(apid.PrefixToolSet)
	page, err = f.db.ListToolCandidates(f.ctx, query)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	require.Empty(t, page.Cursor)

	// Publishing a new generation leaves the matched Tools on their installed
	// source until their own binding migrates.
	require.Greater(t, publishReplacementGenerationForTest(t, f), f.request.Generation)
	query.ToolSetId = f.toolSet.Id
	query.Limit = 10
	pinned, err := f.db.ListToolCandidates(f.ctx, query)
	require.NoError(t, err)
	require.Len(t, pinned.Items, 2)
	for _, item := range pinned.Items {
		require.NotNil(t, item.SourceGeneration)
		require.Equal(t, f.request.Generation, *item.SourceGeneration)
	}
}

// TestToolCandidatesKeywords projects just the named Tool annotation, accepts
// bounded text on both providers, and ignores unusable values.
func TestToolCandidatesKeywords(t *testing.T) {
	ctx, db, tool, definition := standaloneToolForTest(t)
	key := toolschema.SearchKeywordsAnnotation
	_, err := db.UpdateConnectionAnnotations(ctx, tool.ConnectionId, map[string]string{key: "parent-only text"})
	require.NoError(t, err)
	query := ToolCandidateQuery{NamespaceMatchers: []string{tool.Namespace}, Limit: 10}
	// Read the same Tool after each annotation replacement. Parent metadata and
	// unrelated keys deliberately contain distinct text that must not be read.
	for _, test := range []struct {
		name        string
		annotations Annotations
		want        string
	}{
		{"missing", nil, ""},
		{"similar key", Annotations{"agent.authproxy.net/keyword": "other text", "note": "unrelated"}, ""},
		{"quoted Unicode", Annotations{key: `résumé "meeting" 日本語`, "note": "unrelated"}, `résumé "meeting" 日本語`},
		{"exact byte limit", Annotations{key: strings.Repeat("é", toolschema.MaxSearchKeywordsBytes/2)}, strings.Repeat("é", toolschema.MaxSearchKeywordsBytes/2)},
		{"oversized Unicode", Annotations{key: strings.Repeat("é", toolschema.MaxSearchKeywordsBytes/2+1)}, ""},
		{"oversized ASCII", Annotations{key: strings.Repeat("x", toolschema.MaxSearchKeywordsBytes+1)}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			tool.Annotations = test.annotations
			_, err := db.UpdateStandaloneTool(ctx, tool, tool.ActiveRevision, definition.EncryptedDefinition, definition.DefinitionDigest)
			require.NoError(t, err)
			page, err := db.ListToolCandidates(ctx, query)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, test.want, page.Items[0].Keywords)
		})
	}

	// Legacy or corrupted JSON values that aren't annotation strings must not
	// be coerced into searchable text or make the Tool disappear from the scan.
	s := db.(*service)
	for _, value := range []string{`["array keyword"]`, `{"object":"keyword"}`, `17`, `true`, `null`} {
		_, err := s.sq.Update(ToolsTable).Set("annotations", fmt.Sprintf(`{"%s":%s}`, key, value)).
			Where(sq.Eq{"id": tool.Id}).RunWith(s.db).ExecContext(ctx)
		require.NoError(t, err)
		page, err := db.ListToolCandidates(ctx, query)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Empty(t, page.Items[0].Keywords, value)
	}
}

// TestToolCandidatesValidation validates inputs even when an empty namespace or
// alias scope would otherwise short-circuit the query, and honors cancellation.
func TestToolCandidatesValidation(t *testing.T) {
	ctx, db, _, _ := standaloneToolForTest(t)
	for _, test := range []struct {
		name string
		edit func(*ToolCandidateQuery)
	}{
		{"zero limit", func(q *ToolCandidateQuery) { q.Limit = 0 }},
		{"negative limit", func(q *ToolCandidateQuery) { q.Limit = -1 }},
		{"large limit", func(q *ToolCandidateQuery) { q.Limit = MaxToolCandidateLimit + 1 }},
		{"matcher", func(q *ToolCandidateQuery) { q.NamespaceMatchers = []string{"root.**", "invalid**"} }},
		{"selector", func(q *ToolCandidateQuery) { q.LabelSelector = "key in (" }},
		{"toolset id", func(q *ToolCandidateQuery) { q.ToolSetId = apid.New(apid.PrefixConnection) }},
		{"blank verb", func(q *ToolCandidateQuery) { q.AnyVerbs = []string{"read", " \t"} }},
		{"padded verb", func(q *ToolCandidateQuery) { q.AnyVerbs = []string{"read "} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			query := ToolCandidateQuery{Limit: 1}
			test.edit(&query)
			_, err := db.ListToolCandidates(ctx, query)
			require.Error(t, err)
			query.NamespaceMatchers = append(query.NamespaceMatchers, "root.**")
			_, err = db.ListToolCandidates(ctx, query)
			require.Error(t, err)
			if query.AnyVerbs == nil {
				query.AnyVerbs = []string{}
				_, err = db.ListToolCandidates(ctx, query)
				require.Error(t, err)
			}
		})
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := db.ListToolCandidates(canceled, ToolCandidateQuery{NamespaceMatchers: []string{"root.**"}, Limit: 1})
	require.ErrorIs(t, err, context.Canceled)
}

// TestToolCandidatesCursorErrors rejects damaged or invalid continuation state
// and does not expose partial pages when their continuation cannot be encrypted.
func TestToolCandidatesCursorErrors(t *testing.T) {
	ctx, db, base, definition := standaloneToolForTest(t)
	createToolCandidateForTest(t, ctx, db, base, definition, nil, base.Verbs, nil)
	query := ToolCandidateQuery{NamespaceMatchers: []string{base.Namespace}, Limit: 1}
	first, err := db.ListToolCandidates(ctx, query)
	require.NoError(t, err)
	require.NotEmpty(t, first.Cursor)

	// Alter ciphertext without breaking its outer encoding so authentication,
	// rather than only inline-string parsing, must reject the token.
	tampered, err := encfield.ParseInlineString(first.Cursor)
	require.NoError(t, err)
	ciphertext, err := base64.StdEncoding.DecodeString(tampered.Data)
	require.NoError(t, err)
	ciphertext[len(ciphertext)-1] ^= 1
	tampered.Data = base64.StdEncoding.EncodeToString(ciphertext)
	for _, cursor := range []string{"", "invalid", base.Id.String(), tampered.ToInlineString()} {
		page, err := db.ListToolCandidatesFromCursor(ctx, cursor)
		require.Error(t, err)
		require.Empty(t, page.Items)
		require.Empty(t, page.Cursor)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = db.ListToolCandidatesFromCursor(canceled, first.Cursor)
	require.ErrorIs(t, err, context.Canceled)

	// Restored payloads still require validation even though the token passed
	// decryption, for example after a producer bug or future format change.
	s := db.(*service)
	payload, err := pagination.ParseCursor[toolCandidateCursor](ctx, s.cursorEncryptor, first.Cursor)
	require.NoError(t, err)
	for _, test := range []struct {
		name string
		edit func(*toolCandidateCursor)
	}{
		{"missing position", func(c *toolCandidateCursor) { c.AfterID = apid.Nil }},
		{"wrong position type", func(c *toolCandidateCursor) { c.AfterID = base.ConnectionId }},
		{"invalid position", func(c *toolCandidateCursor) { c.AfterID = apid.ID("invalid") }},
		{"zero limit", func(c *toolCandidateCursor) { c.Limit = 0 }},
		{"large limit", func(c *toolCandidateCursor) { c.Limit = MaxToolCandidateLimit + 1 }},
		{"matcher", func(c *toolCandidateCursor) { c.NamespaceMatchers = []string{"invalid**"} }},
		{"selector", func(c *toolCandidateCursor) { c.LabelSelector = "key in (" }},
		{"toolset id", func(c *toolCandidateCursor) { c.ToolSetId = base.ConnectionId }},
		{"blank verb", func(c *toolCandidateCursor) { c.AnyVerbs = []string{" "} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := *payload
			test.edit(&invalid)
			cursor, err := pagination.MakeCursor(ctx, s.cursorEncryptor, invalid)
			require.NoError(t, err)
			page, err := db.ListToolCandidatesFromCursor(ctx, cursor)
			require.Error(t, err)
			require.Empty(t, page.Items)
			require.Empty(t, page.Cursor)
		})
	}
	// Empty aliases must survive encoding as an empty set, never become the nil
	// value that would omit the alias restriction entirely.
	payload.AnyVerbs = []string{}
	cursor, err := pagination.MakeCursor(ctx, s.cursorEncryptor, payload)
	require.NoError(t, err)
	page, err := db.ListToolCandidatesFromCursor(ctx, cursor)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	require.Empty(t, page.Cursor)

	db.SetCursorEncryptor(pagination.NewDefaultCursorEncryptor(nil))
	page, err = db.ListToolCandidates(ctx, query)
	require.Error(t, err, "an invalid AES key must fail continuation creation")
	require.Empty(t, page.Items)
	require.Empty(t, page.Cursor)
	query.Limit = MaxToolCandidateLimit
	page, err = db.ListToolCandidates(ctx, query)
	require.NoError(t, err, "a final page does not need cursor encryption")
	require.Len(t, page.Items, 2)
	require.Empty(t, page.Cursor)
}
