package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

// toolSearchEntry supplies both the cheap candidate and its later execution
// capture so tests can model changes between the two reads.
type toolSearchEntry struct {
	candidate  database.ToolCandidate
	snapshot   database.ToolExecutionSnapshot
	definition toolschema.ToolDefinition
}

// newToolSearchEntry reuses one fixture's service and mock dependencies while
// assigning each candidate an independent connection and encrypted revision.
func newToolSearchEntry(f *toolAuthorizationFixture, sequence int, name common.ResourceName, state database.ConnectionState) toolSearchEntry {
	snapshot := *f.snapshot
	snapshot.ToolName = name
	snapshot.Revision.ToolId = apid.ID(fmt.Sprintf("tol_%015d", sequence))
	snapshot.Revision.EncryptedDefinition.Data = snapshot.Revision.ToolId.String()
	snapshot.Connection.Id = apid.New(apid.PrefixConnection)
	snapshot.Revision.ConnectionId = snapshot.Connection.Id
	snapshot.Connection.State = state
	snapshot.Connection.HealthState = database.ConnectionHealthStateUnhealthy
	snapshot.ToolLabels = database.Labels{"env": "production"}
	snapshot.ToolSearchKeywords = "calendar"
	definition := f.definition
	definition.Description = "Read a calendar item."
	candidate := database.ToolCandidate{
		Id: snapshot.Revision.ToolId, Namespace: snapshot.Connection.Namespace, Name: name,
		ConnectionId: snapshot.Connection.Id, ConnectionName: snapshot.Connection.Name,
		ActiveRevision: snapshot.Revision.Revision, Description: definition.Description, Verbs: definition.Verbs,
		ToolSetId: snapshot.ToolSetId, Labels: maps.Clone(snapshot.ToolLabels), Keywords: snapshot.ToolSearchKeywords,
	}
	return toolSearchEntry{candidate: candidate, snapshot: snapshot, definition: definition}
}

// expectToolSearchCapture permits one snapshot read and definition decryption.
// A competitive, unchanged, configured candidate also checks its connector.
func expectToolSearchCapture(t *testing.T, f *toolAuthorizationFixture, entry *toolSearchEntry, checkConnector bool) {
	t.Helper()
	plaintext, err := json.Marshal(entry.definition)
	require.NoError(t, err)
	ctx := t.Context()
	f.db.EXPECT().GetToolExecutionSnapshot(ctx, entry.candidate.Id).Return(&entry.snapshot, nil)
	f.encrypt.EXPECT().Decrypt(ctx, entry.snapshot.Revision.EncryptedDefinition).Return(plaintext, nil)
	if checkConnector {
		f.encrypt.EXPECT().DecryptString(ctx, entry.snapshot.Connector.EncryptedDefinition).Return(`{"auth":{"type":"no-auth"}}`, nil)
	}
}

// TestSearchToolDescriptorBatchReadinessAndLookahead verifies the extra slot is
// filled by an eligible descriptor and unready replacements retain prior hits.
func TestSearchToolDescriptorBatchReadinessAndLookahead(t *testing.T) {
	const verb = "tool:calendar.lookup"
	for _, includeUnavailable := range []bool{false, true} {
		t.Run(fmt.Sprintf("includeUnavailable=%t", includeUnavailable), func(t *testing.T) {
			f := newToolDescribeFixture(t, verb)
			ctx := t.Context()
			auth := toolInvocationAuth(toolInvocationGrant(verb), toolInvocationGrant(verb))
			// Two high-ranked unavailable Tools surround seven ready name-independent
			// text matches. The second unavailable hit arrives after a full batch.
			entries := []toolSearchEntry{newToolSearchEntry(f, 1, "calendar", database.ConnectionStateDisabled)}
			for i := 2; i <= 7; i++ {
				entries = append(entries, newToolSearchEntry(f, i, "lookup", database.ConnectionStateConfigured))
			}
			entries = append(entries,
				newToolSearchEntry(f, 8, "calendar", database.ConnectionStateDisabled),
				newToolSearchEntry(f, 9, "lookup", database.ConnectionStateConfigured))
			var candidates []database.ToolCandidate
			for _, entry := range entries {
				candidates = append(candidates, entry.candidate)
			}
			f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(database.ToolCandidatePage{Items: candidates}, nil)

			// Every competitive candidate is hydrated only once. The final lower
			// ranked candidate is pruned without any snapshot read or decryption.
			for i := range entries[:8] {
				if includeUnavailable && i == 6 {
					// The earlier unavailable result already fills this slot.
					continue
				}
				expectToolSearchCapture(t, f, &entries[i], entries[i].snapshot.Connection.State == database.ConnectionStateConfigured)
			}
			query := api.ToolSearchQuery{Query: "calendar", IncludeUnavailable: includeUnavailable}
			got, err := f.service.searchToolDescriptorBatch(ctx, auth, query, nil)
			require.NoError(t, err)
			require.Len(t, got, api.DefaultToolSearchLimit+1)

			// The page is ready-only by default. Including unavailable preserves
			// ranking while reporting the actual lifecycle and separate probe state.
			order := []int{1, 2, 3, 4, 5, 6}
			if includeUnavailable {
				order = []int{0, 7, 1, 2, 3, 4}
			}
			for i, idx := range order {
				d := got[i].descriptor
				require.Equal(t, entries[idx].candidate.Id.String(), d.ToolID)
				require.Equal(t, entries[idx].candidate.Id, got[i].position.id)
				if entries[idx].snapshot.Connection.State == database.ConnectionStateConfigured {
					require.Equal(t, api.ToolReadinessStateReady, d.Readiness.State)
				} else {
					require.Equal(t, api.ToolReadinessStateUnavailable, d.Readiness.State)
					require.Equal(t, "CONNECTION_UNAVAILABLE", d.Readiness.Reason)
				}
				require.Equal(t, connectionschema.ConnectionHealthStateUnhealthy, d.ConnectionHealth.State)
				require.Equal(t, api.ToolSchemaDetailNone, d.Schema)
				require.Empty(t, d.InputSchema)
				require.Empty(t, d.OutputSchema)
			}
		})
	}
}

// TestSearchToolDescriptorBatchSkipsChangedCapture verifies the original
// candidate cannot authorize or rank a changed revision or different metadata.
func TestSearchToolDescriptorBatchSkipsChangedCapture(t *testing.T) {
	const verb, selector = "tool:calendar.lookup", "env=production"
	for _, tc := range []struct {
		name   string
		change func(*toolSearchEntry)
	}{
		{"revision", func(e *toolSearchEntry) { e.snapshot.Revision.Revision++ }},
		{"labels", func(e *toolSearchEntry) { e.snapshot.ToolLabels["env"] = "staging" }},
		{"keywords", func(e *toolSearchEntry) { e.snapshot.ToolSearchKeywords = "other" }},
		{"ToolSet owner", func(e *toolSearchEntry) { e.snapshot.ToolSetId = apid.New(apid.PrefixToolSet) }},
		{"name", func(e *toolSearchEntry) { e.snapshot.ToolName = "other" }},
		{"description", func(e *toolSearchEntry) { e.definition.Description = "Changed description." }},
		{"namespace", func(e *toolSearchEntry) { e.snapshot.Connection.Namespace = "root.product.other" }},
		{"connection", func(e *toolSearchEntry) {
			e.snapshot.Connection.Id = apid.New(apid.PrefixConnection)
			e.snapshot.Revision.ConnectionId = e.snapshot.Connection.Id
		}},
		{"captured ACL denial", func(e *toolSearchEntry) { e.definition.Verbs = []string{"tool:other"} }},
		{"deleted", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newToolDescribeFixture(t, verb)
			ctx := t.Context()
			auth := toolInvocationAuth(toolInvocationGrant(verb), toolInvocationGrant(verb))
			stale := newToolSearchEntry(f, 1, "calendar", database.ConnectionStateConfigured)
			current := newToolSearchEntry(f, 2, "lookup", database.ConnectionStateConfigured)
			expected := toolScanQueryForTest(selector, verb)
			expected.ToolSetId = current.candidate.ToolSetId
			f.db.EXPECT().ListToolCandidates(ctx, expected).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{stale.candidate, current.candidate}}, nil)

			// The first candidate disappears or no longer matches its capture. No
			// connector decryption or readiness evaluation is permitted for it.
			if tc.change == nil {
				f.db.EXPECT().GetToolExecutionSnapshot(ctx, stale.candidate.Id).Return(nil, database.ErrNotFound)
			} else {
				tc.change(&stale)
				expectToolSearchCapture(t, f, &stale, false)
			}
			expectToolSearchCapture(t, f, &current, true)

			// The next valid candidate remains eligible and the stale capture is
			// absent even when unavailable Tools would otherwise be included.
			query := api.ToolSearchQuery{Query: "calendar", LabelSelector: selector, ToolSetID: current.candidate.ToolSetId.String(), IncludeUnavailable: true, Limit: util.ToPtr(1)}
			got, err := f.service.searchToolDescriptorBatch(ctx, auth, query, nil)
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Equal(t, current.candidate.Id.String(), got[0].descriptor.ToolID)
		})
	}
}

// TestSearchToolDescriptorBatchFullSchemas preserves the exact schemas and
// captured revision using the shared describe projection.
func TestSearchToolDescriptorBatchFullSchemas(t *testing.T) {
	const verb = "tool:calendar.lookup"
	f := newToolDescribeFixture(t, verb)
	ctx := t.Context()
	auth := toolInvocationAuth(toolInvocationGrant(verb), nil)
	entry := newToolSearchEntry(f, 1, "calendar", database.ConnectionStateConfigured)
	entry.definition.InputSchema = common.RawJSON(`{"type":"object","properties":{"limit":{"type":"integer","maximum":9007199254740993}}}`)
	entry.definition.OutputSchema = common.RawJSON(`false`)
	f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{entry.candidate}}, nil)
	expectToolSearchCapture(t, f, &entry, true)

	// Full detail returns executable schemas unchanged, with source identity
	// and readiness from the same authorized snapshot.
	got, err := f.service.searchToolDescriptorBatch(ctx, auth, api.ToolSearchQuery{Schema: api.ToolSchemaDetailFull}, nil)
	require.NoError(t, err)
	require.Len(t, got, 1)
	descriptor := got[0].descriptor
	require.NoError(t, descriptor.Validate(nil))
	require.Equal(t, entry.snapshot.Revision.Revision, descriptor.Revision)
	require.Equal(t, entry.definition.InputSchema, descriptor.InputSchema)
	require.Equal(t, entry.definition.OutputSchema, descriptor.OutputSchema)
	require.Equal(t, api.ToolSchemaDetailFull, descriptor.Schema)
}
