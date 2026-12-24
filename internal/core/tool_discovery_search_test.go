package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	mockLog "github.com/rmorlok/authproxy/internal/aplog/mock"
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
	snapshot.ToolCreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(sequence) * time.Minute)
	snapshot.ToolUpdatedAt = snapshot.ToolCreatedAt.Add(time.Hour)
	definition := f.definition
	definition.Description = "Read a calendar item."
	candidate := database.ToolCandidate{
		Id: snapshot.Revision.ToolId, Namespace: snapshot.Connection.Namespace, Name: name,
		ConnectionId: snapshot.Connection.Id, ConnectionName: snapshot.Connection.Name,
		ConnectionState: snapshot.Connection.State, ConnectorId: snapshot.Connection.ConnectorId,
		ConnectorGeneration: snapshot.Connection.ConnectorGeneration, SourceGeneration: util.CloneValue(snapshot.Revision.SourceGeneration),
		ActiveRevision: snapshot.Revision.Revision, Description: definition.Description, Verbs: definition.Verbs,
		ToolSetId: snapshot.ToolSetId, Labels: maps.Clone(snapshot.ToolLabels), Keywords: snapshot.ToolSearchKeywords,
		CreatedAt: snapshot.ToolCreatedAt, UpdatedAt: snapshot.ToolUpdatedAt,
	}
	return toolSearchEntry{candidate: candidate, snapshot: snapshot, definition: definition}
}

// TestSearchToolDescriptorBatchSkipsChangedTimestamp verifies a Tool whose
// requested sort timestamp changes during hydration cannot occupy a slot at
// the captured sort position.
func TestSearchToolDescriptorBatchSkipsChangedTimestamp(t *testing.T) {
	const verb = "tool:calendar.lookup"
	for _, tc := range []struct {
		order  string
		change func(*database.ToolExecutionSnapshot)
	}{
		{"created_at asc", func(s *database.ToolExecutionSnapshot) { s.ToolCreatedAt = s.ToolCreatedAt.Add(time.Second) }},
		{"updated_at asc", func(s *database.ToolExecutionSnapshot) { s.ToolUpdatedAt = s.ToolUpdatedAt.Add(time.Second) }},
	} {
		t.Run(tc.order, func(t *testing.T) {
			f := newToolDescribeFixture(t, verb)
			ctx := t.Context()
			auth := toolInvocationAuth(toolInvocationGrant(verb), nil)
			stale := newToolSearchEntry(f, 1, "calendar", database.ConnectionStateConfigured)
			current := newToolSearchEntry(f, 2, "lookup", database.ConnectionStateConfigured)
			f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{stale.candidate, current.candidate}}, nil)

			// The first tool's sort timestamp no longer matches the candidate.
			// Only the unchanged tool goes through readiness evaluation.
			tc.change(&stale.snapshot)
			expectToolSearchCapture(t, f, &stale, false)
			expectToolSearchCapture(t, f, &current, true)
			got, err := f.service.searchToolDescriptorBatch(ctx, auth, api.ToolSearchQuery{OrderBy: util.ToPtr(tc.order)}, nil)
			require.NoError(t, err)
			require.Len(t, got.items, 1)
			require.Equal(t, current.candidate.Id.String(), got.items[0].descriptor.ToolID)
		})
	}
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
			require.Len(t, got.items, api.DefaultToolSearchLimit+1)

			// The page is ready-only by default. Including unavailable preserves
			// ranking while reporting the actual lifecycle and separate probe state.
			order := []int{1, 2, 3, 4, 5, 6}
			if includeUnavailable {
				order = []int{0, 7, 1, 2, 3, 4}
			}
			for i, idx := range order {
				d := got.items[i].descriptor
				require.Equal(t, entries[idx].candidate.Id.String(), d.ToolID)
				require.Equal(t, entries[idx].candidate.Id, got.items[i].position.id)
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
			require.Len(t, got.items, 1)
			require.Equal(t, current.candidate.Id.String(), got.items[0].descriptor.ToolID)
		})
	}
}

// expectFailedToolSearchRead injects an error or malformed decrypted definition
// at the selected stage without allowing any later work for that candidate.
func expectFailedToolSearchRead(t *testing.T, f *toolAuthorizationFixture, entry *toolSearchEntry, stage, plaintext string, err error) {
	t.Helper()
	ctx := t.Context()
	switch stage {
	case "snapshot":
		f.db.EXPECT().GetToolExecutionSnapshot(ctx, entry.candidate.Id).Return(nil, err)
	case "tool":
		f.db.EXPECT().GetToolExecutionSnapshot(ctx, entry.candidate.Id).Return(&entry.snapshot, nil)
		f.encrypt.EXPECT().Decrypt(ctx, entry.snapshot.Revision.EncryptedDefinition).Return([]byte(plaintext), err)
	case "connector":
		expectToolSearchCapture(t, f, entry, false)
		f.encrypt.EXPECT().DecryptString(ctx, entry.snapshot.Connector.EncryptedDefinition).Return(plaintext, err)
	default:
		t.Fatalf("unknown definition load stage %q", stage)
	}
}

// TestSearchToolDescriptorBatchSkipsUnreadableDefinitions ensures one damaged
// definition cannot suppress healthy search results or expose its private error.
func TestSearchToolDescriptorBatchSkipsUnreadableDefinitions(t *testing.T) {
	const verb = "tool:calendar.lookup"
	loadError := errors.New("private-definition-data")
	for _, tc := range []struct {
		name, stage, plaintext string
		err                    error
	}{
		{"Tool decrypt", "tool", "", loadError},
		{"Tool decode", "tool", `{"private-definition-data":true}`, nil},
		{"connector decrypt", "connector", "", loadError},
		{"connector decode", "connector", `{"auth":"private-definition-data"`, nil},
	} {
		for _, includeUnavailable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/includeUnavailable=%t", tc.name, includeUnavailable), func(t *testing.T) {
				f := newToolDescribeFixture(t, verb)
				logger, handler := mockLog.NewTestLogger(t)
				f.service.logger = logger
				ctx := t.Context()
				auth := toolInvocationAuth(toolInvocationGrant(verb), nil)
				broken := newToolSearchEntry(f, 1, "calendar", database.ConnectionStateConfigured)
				broken.snapshot.Connector.EncryptedDefinition.Data = "unreadable-connector-definition"
				healthy := newToolSearchEntry(f, 2, "lookup", database.ConnectionStateConfigured)
				f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{broken.candidate, healthy.candidate}}, nil)

				// The highest-ranked candidate cannot be read. Discovery proceeds
				// to the lower-ranked healthy Tool instead of filling a slot or failing.
				expectFailedToolSearchRead(t, f, &broken, tc.stage, tc.plaintext, tc.err)
				expectToolSearchCapture(t, f, &healthy, true)
				query := api.ToolSearchQuery{Query: "calendar", IncludeUnavailable: includeUnavailable}
				got, err := f.service.searchToolDescriptorBatch(ctx, auth, query, nil)
				require.NoError(t, err)
				require.Len(t, got.items, 1)
				require.Equal(t, healthy.candidate.Id.String(), got.items[0].descriptor.ToolID)
				require.Equal(t, api.ToolReadinessStateReady, got.items[0].descriptor.Readiness.State)

				// The warning identifies the failed revision without logging any
				// source text or the underlying decryption or decoding error.
				require.Len(t, handler.Logs, 1)
				warning := handler.Logs[0]
				require.Equal(t, slog.LevelWarn, warning.Level)
				require.NotContains(t, warning.Message, "private-definition-data")
				require.ElementsMatch(t, []slog.Attr{
					slog.String("tool_id", broken.candidate.Id.String()),
					slog.Uint64("revision", broken.candidate.ActiveRevision),
				}, warning.Attrs)
			})
		}
	}
}

// TestSearchToolDescriptorBatchPropagatesReadFailures checks errors that affect
// the overall search, including wrapped context errors at definition stages.
func TestSearchToolDescriptorBatchPropagatesReadFailures(t *testing.T) {
	const verb = "tool:calendar.lookup"
	dbError := errors.New("snapshot database unavailable")
	for _, tc := range []struct {
		name, stage string
		err         error
	}{
		{"snapshot database failure", "snapshot", dbError},
		{"Tool decrypt canceled", "tool", context.Canceled},
		{"Tool decrypt deadline exceeded", "tool", context.DeadlineExceeded},
		{"connector decrypt canceled", "connector", context.Canceled},
		{"connector decrypt deadline exceeded", "connector", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newToolDescribeFixture(t, verb)
			ctx := t.Context()
			auth := toolInvocationAuth(toolInvocationGrant(verb), nil)
			broken := newToolSearchEntry(f, 1, "calendar", database.ConnectionStateConfigured)
			healthy := newToolSearchEntry(f, 2, "lookup", database.ConnectionStateConfigured)
			f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{broken.candidate, healthy.candidate}}, nil)

			// A dependency may wrap its error. Strict mock expectations ensure
			// discovery aborts before reading the next otherwise eligible Tool.
			expectFailedToolSearchRead(t, f, &broken, tc.stage, "", fmt.Errorf("read failed: %w", tc.err))
			_, err := f.service.searchToolDescriptorBatch(ctx, auth, api.ToolSearchQuery{Query: "calendar", IncludeUnavailable: true}, nil)
			require.ErrorIs(t, err, tc.err)
		})
	}
}

// TestSearchToolDescriptorBatchSchemaDetails verifies the requested schema
// projection and captured revision using the shared describe projection.
func TestSearchToolDescriptorBatchSchemaDetails(t *testing.T) {
	const verb = "tool:calendar.lookup"
	f := newToolDescribeFixture(t, verb)
	ctx := t.Context()
	auth := toolInvocationAuth(toolInvocationGrant(verb), nil)
	entry := newToolSearchEntry(f, 1, "calendar", database.ConnectionStateConfigured)
	entry.definition.InputSchema = common.RawJSON(toolDescriptorInputSchemaForTest)
	entry.definition.OutputSchema = common.RawJSON(`false`)
	entry.snapshot.ToolUsage = "\nChoose a calendar.\t"
	entry.snapshot.ToolExamples = `[{"limit":9007199254740993}]`
	for _, detail := range []api.ToolSchemaDetail{api.ToolSchemaDetailFull, api.ToolSchemaDetailCompact, api.ToolSchemaDetailNone} {
		f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{entry.candidate}}, nil)
		expectToolSearchCapture(t, f, &entry, true)

		// The search schema mode controls the same authorized projection as
		// describe. Full and compact retain constraints and the boolean output,
		// while only full includes the bounded guidance from the same capture.
		got, err := f.service.searchToolDescriptorBatch(ctx, auth, api.ToolSearchQuery{Schema: detail}, nil)
		require.NoError(t, err)
		require.Len(t, got.items, 1)
		descriptor := got.items[0].descriptor
		require.NoError(t, descriptor.Validate(nil))
		require.Equal(t, entry.snapshot.Revision.Revision, descriptor.Revision)
		require.Equal(t, detail, descriptor.Schema)
		switch detail {
		case api.ToolSchemaDetailFull:
			require.Equal(t, entry.definition.InputSchema, descriptor.InputSchema)
			require.Equal(t, entry.definition.OutputSchema, descriptor.OutputSchema)
			require.Equal(t, "Choose a calendar.", descriptor.Usage)
			require.Equal(t, entry.snapshot.ToolExamples, string(descriptor.Examples))
		case api.ToolSchemaDetailCompact:
			require.JSONEq(t, compactToolDescriptorInputSchemaForTest, string(descriptor.InputSchema))
			require.Contains(t, string(descriptor.InputSchema), "9007199254740993")
			require.Equal(t, entry.definition.OutputSchema, descriptor.OutputSchema)
			require.Empty(t, descriptor.Usage)
			require.Empty(t, descriptor.Examples)
		case api.ToolSchemaDetailNone:
			require.Empty(t, descriptor.InputSchema)
			require.Empty(t, descriptor.OutputSchema)
			require.Empty(t, descriptor.Usage)
			require.Empty(t, descriptor.Examples)
		}
	}
}

// TestSearchToolDescriptorBatchSkipsInvalidCompactSchema checks that a stored
// schema that cannot be projected does not prevent subsequent healthy results.
func TestSearchToolDescriptorBatchSkipsInvalidCompactSchema(t *testing.T) {
	const verb = "tool:calendar.lookup"
	f := newToolDescribeFixture(t, verb)
	ctx := t.Context()
	auth := toolInvocationAuth(toolInvocationGrant(verb), nil)
	broken := newToolSearchEntry(f, 1, "calendar", database.ConnectionStateConfigured)
	broken.definition.InputSchema = common.RawJSON(`[]`)
	healthy := newToolSearchEntry(f, 2, "lookup", database.ConnectionStateConfigured)
	f.db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{broken.candidate, healthy.candidate}}, nil)
	expectToolSearchCapture(t, f, &broken, true)
	expectToolSearchCapture(t, f, &healthy, true)

	// A malformed legacy schema cannot fill a compact descriptor slot, even
	// with includeUnavailable enabled. The next valid Tool remains visible.
	query := api.ToolSearchQuery{Query: "calendar", Schema: api.ToolSchemaDetailCompact, IncludeUnavailable: true}
	got, err := f.service.searchToolDescriptorBatch(ctx, auth, query, nil)
	require.NoError(t, err)
	require.Len(t, got.items, 1)
	require.Equal(t, healthy.candidate.Id.String(), got.items[0].descriptor.ToolID)
	require.NoError(t, got.items[0].descriptor.Validate(nil))
}
