package core

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	"github.com/stretchr/testify/require"
)

// expectToolSearchCursorDecrypt lets the service decrypt precisely the cursor
// supplied by the test, keeping definition ciphertext expectations independent.
func expectToolSearchCursorDecrypt(t *testing.T, f *toolAuthorizationFixture, cipher *pagination.DefaultCursorEncryptor, token string) {
	t.Helper()
	field, err := encfield.ParseInlineString(token)
	require.NoError(t, err)
	f.encrypt.EXPECT().Decrypt(t.Context(), field).DoAndReturn(cipher.Decrypt)
}

// TestSearchToolsPaginatesAuthorizedDescriptors checks lookahead handling,
// deterministic rank continuation, and reauthorization of a resumed page.
func TestSearchToolsPaginatesAuthorizedDescriptors(t *testing.T) {
	const verb, selector = "tool:calendar.lookup", "env=production"
	f := newToolDescribeFixture(t, verb)
	ctx := t.Context()
	cipher := pagination.NewRandomCursorEncryptor()
	denied := newToolSearchEntry(f, 1, "calendar", database.ConnectionStateConfigured)
	var entries []toolSearchEntry
	for i := 2; i <= 8; i++ {
		name := "lookup"
		if i == 8 {
			name = "calendar"
		}
		entries = append(entries, newToolSearchEntry(f, i, common.ResourceName(name), database.ConnectionStateConfigured))
	}

	// The JWT permits the seven entries and excludes the separate connection
	// holding the first, higher-ranked Tool in the database scan.
	restrictions := toolInvocationGrant(verb)
	candidates := []database.ToolCandidate{denied.candidate}
	for i := range entries {
		entry := &entries[i]
		restrictions[0].ResourceIds = append(restrictions[0].ResourceIds, entry.candidate.ConnectionId.String())
		candidates = append(candidates, entry.candidate)
		expectToolSearchCapture(t, f, entry, true)
	}
	auth := toolInvocationAuth(toolInvocationGrant(verb), restrictions)
	query := api.ToolSearchQuery{Query: "calendar", LabelSelector: selector, ToolSetID: f.snapshot.ToolSetId.String()}
	dbQuery := toolScanQueryForTest(selector, verb)
	dbQuery.ToolSetId = f.snapshot.ToolSetId
	f.db.EXPECT().ListToolCandidates(ctx, dbQuery).Return(database.ToolCandidatePage{Items: candidates}, nil)
	f.encrypt.EXPECT().EncryptGlobal(ctx, gomock.Any()).DoAndReturn(cipher.EncryptGlobal)

	// The default limit emits five descriptors, even though the ranker fills an
	// additional lookahead slot. The cursor describes the last emitted Tool.
	first, err := f.service.SearchTools(ctx, auth, query)
	require.NoError(t, err)
	require.NoError(t, first.Validate())
	require.Len(t, first.Items, api.DefaultToolSearchLimit)
	require.Equal(t, entries[6].candidate.Id.String(), first.Items[0].ToolID)
	for i := 1; i < len(first.Items); i++ {
		require.Equal(t, entries[i-1].candidate.Id.String(), first.Items[i].ToolID)
	}
	require.NotEmpty(t, first.Metadata.Continue)
	require.Nil(t, first.Metadata.RemainingItemCount)
	cursor, err := pagination.ParseCursor[toolSearchCursor](ctx, cipher, first.Metadata.Continue)
	require.NoError(t, err)
	require.Equal(t, "tool-search:v3", cursor.Purpose)
	require.Equal(t, auth.MustGetActor().GetId(), cursor.ActorID)
	require.Equal(t, api.DefaultToolSearchLimit, cursor.Limit)
	require.Equal(t, entries[3].candidate.Id, cursor.AfterID)
	require.Positive(t, cursor.AfterScore)
	require.Nil(t, cursor.AfterTimestamp)
	require.NotEmpty(t, cursor.ScopeFingerprint)
	require.NotEmpty(t, cursor.QueryFingerprint)
	require.NotEmpty(t, cursor.CatalogFingerprint)

	// A denied candidate changes between pages. It cannot affect this caller's
	// catalog fingerprint. Explicit defaults are equivalent to omitted defaults.
	candidates[0].ActiveRevision++
	candidates[0].Keywords = "changed denied catalog"
	query.Schema, query.Limit = api.ToolSchemaDetailNone, util.ToPtr(api.DefaultToolSearchLimit)
	query.OrderBy = util.ToPtr("relevance DESC")
	query.Continue = first.Metadata.Continue
	expectToolSearchCursorDecrypt(t, f, cipher, query.Continue)
	f.db.EXPECT().ListToolCandidates(ctx, dbQuery).Return(database.ToolCandidatePage{Items: candidates}, nil)
	expectToolSearchCapture(t, f, &entries[4], true)
	expectToolSearchCapture(t, f, &entries[5], true)

	// Hydrate and return the remaining two eligible Tools. The previous page's
	// lookahead descriptor becomes the first result of this page.
	last, err := f.service.SearchTools(ctx, auth, query)
	require.NoError(t, err)
	require.NoError(t, last.Validate())
	require.Len(t, last.Items, 2)
	require.Equal(t, entries[4].candidate.Id.String(), last.Items[0].ToolID)
	require.Equal(t, entries[5].candidate.Id.String(), last.Items[1].ToolID)
	require.Empty(t, last.Metadata.Continue)
}

// toolSearchContinuationFixture holds an issued continuation and the authorized
// query and retained candidate metadata for cursor validation tests.
type toolSearchContinuationFixture struct {
	fixture *toolAuthorizationFixture
	auth    *authcore.RequestAuth
	query   api.ToolSearchQuery
	dbQuery database.ToolCandidateQuery
	cipher  *pagination.DefaultCursorEncryptor
	entries [2]toolSearchEntry
}

// newToolSearchContinuationFixture performs a real first-page search over two
// matching Tools and returns an encrypted one-item continuation to resume.
func newToolSearchContinuationFixture(t *testing.T) *toolSearchContinuationFixture {
	t.Helper()
	return newOrderedToolSearchContinuationFixture(t, nil)
}

// newOrderedToolSearchContinuationFixture issues a cursor for a selected order.
func newOrderedToolSearchContinuationFixture(t *testing.T, orderBy *string) *toolSearchContinuationFixture {
	t.Helper()
	const verb, selector = "tool:calendar.lookup", "env=production"
	f := newToolDescribeFixture(t, verb)
	ctx := t.Context()
	auth := toolInvocationAuth(toolInvocationGrant(verb, "tool:calendar.write"), toolInvocationGrant(verb))
	actor := auth.GetActor()
	actor.ExternalId = "owner"
	actor.Labels = map[string]string{"team": "one"}
	actor.Annotations = map[string]string{"tenant": "alpha"}
	query := api.ToolSearchQuery{Query: "calendar", LabelSelector: selector, ToolSetID: f.snapshot.ToolSetId.String(), Limit: util.ToPtr(1), OrderBy: orderBy}
	dbQuery := toolScanQueryForTest(selector, verb)
	dbQuery.ToolSetId = f.snapshot.ToolSetId
	cipher := pagination.NewRandomCursorEncryptor()
	entries := [2]toolSearchEntry{
		newToolSearchEntry(f, 1, "calendar", database.ConnectionStateConfigured),
		newToolSearchEntry(f, 2, "lookup", database.ConnectionStateConfigured),
	}
	f.db.EXPECT().ListToolCandidates(ctx, dbQuery).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{entries[0].candidate, entries[1].candidate}}, nil)
	for i := range entries {
		expectToolSearchCapture(t, f, &entries[i], true)
	}
	f.encrypt.EXPECT().EncryptGlobal(ctx, gomock.Any()).DoAndReturn(cipher.EncryptGlobal)
	first, err := f.service.SearchTools(ctx, auth, query)
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.NotEmpty(t, first.Metadata.Continue)
	query.Continue = first.Metadata.Continue
	return &toolSearchContinuationFixture{fixture: f, auth: auth, query: query, dbQuery: dbQuery, cipher: cipher, entries: entries}
}

// TestSearchToolsRejectsChangedCursorScope checks that changing any permission
// input (stale -> ErrStaleContinuation) or query/caller identity (invalid ->
// ErrInvalidArgument) rejects the continuation before candidate reads.
func TestSearchToolsRejectsChangedCursorScope(t *testing.T) {
	f := newToolSearchContinuationFixture(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name    string
		wantErr error
		change  func(*authcore.RequestAuth, *api.ToolSearchQuery)
	}{
		{"different actor", ErrInvalidArgument, func(a *authcore.RequestAuth, _ *api.ToolSearchQuery) { a.GetActor().Id = apid.New(apid.PrefixActor) }},
		{"actor external ID", ErrStaleContinuation, func(a *authcore.RequestAuth, _ *api.ToolSearchQuery) { a.GetActor().ExternalId = "other" }},
		{"actor namespace", ErrStaleContinuation, func(a *authcore.RequestAuth, _ *api.ToolSearchQuery) { a.GetActor().Namespace = "root.product" }},
		{"actor labels", ErrStaleContinuation, func(a *authcore.RequestAuth, _ *api.ToolSearchQuery) { a.GetActor().Labels["team"] = "two" }},
		{"actor annotations", ErrStaleContinuation, func(a *authcore.RequestAuth, _ *api.ToolSearchQuery) { a.GetActor().Annotations["tenant"] = "beta" }},
		{"actor permissions", ErrStaleContinuation, func(a *authcore.RequestAuth, _ *api.ToolSearchQuery) {
			a.GetActor().Permissions = toolInvocationGrant("tool:calendar.lookup")
		}},
		{"JWT restrictions", ErrStaleContinuation, func(a *authcore.RequestAuth, _ *api.ToolSearchQuery) { a.SetPermissions(nil) }},
		{"query text", ErrInvalidArgument, func(_ *authcore.RequestAuth, q *api.ToolSearchQuery) { q.Query = "Calendar" }},
		{"label selector", ErrInvalidArgument, func(_ *authcore.RequestAuth, q *api.ToolSearchQuery) { q.LabelSelector = "env=staging" }},
		{"ToolSet", ErrInvalidArgument, func(_ *authcore.RequestAuth, q *api.ToolSearchQuery) {
			q.ToolSetID = apid.New(apid.PrefixToolSet).String()
		}},
		{"schema detail", ErrInvalidArgument, func(_ *authcore.RequestAuth, q *api.ToolSearchQuery) { q.Schema = api.ToolSchemaDetailCompact }},
		{"availability", ErrInvalidArgument, func(_ *authcore.RequestAuth, q *api.ToolSearchQuery) { q.IncludeUnavailable = true }},
		{"different order field", ErrInvalidArgument, func(_ *authcore.RequestAuth, q *api.ToolSearchQuery) { q.OrderBy = util.ToPtr("id desc") }},
		{"different order direction", ErrInvalidArgument, func(_ *authcore.RequestAuth, q *api.ToolSearchQuery) { q.OrderBy = util.ToPtr("relevance asc") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Copy the original caller scope and change only the selected input.
			actor := *f.auth.GetActor()
			actor.Labels, actor.Annotations = maps.Clone(actor.Labels), maps.Clone(actor.Annotations)
			auth := authcore.NewAuthenticatedRequestAuthWithPermissions(&actor, f.auth.GetPermissions())
			query := f.query.WithDefaults()
			tc.change(auth, &query)
			field, err := encfield.ParseInlineString(query.Continue)
			require.NoError(t, err)
			f.fixture.encrypt.EXPECT().Decrypt(ctx, field).DoAndReturn(f.cipher.Decrypt)

			// Strict expectations allow decrypting the cursor only and prohibit
			// any database work for the mismatched scope.
			page, err := f.fixture.service.SearchTools(ctx, auth, query)
			require.ErrorIs(t, err, tc.wantErr)
			require.Nil(t, page)
		})
	}
}

// TestSearchToolsRejectsMalformedCursor verifies ciphertext integrity, token
// domain separation, and validation of the decoded continuation position.
func TestSearchToolsRejectsMalformedCursor(t *testing.T) {
	f := newToolSearchContinuationFixture(t)
	ctx := t.Context()
	valid, err := pagination.ParseCursor[toolSearchCursor](ctx, f.cipher, f.query.Continue)
	require.NoError(t, err)

	// A token with no encrypted-field envelope is invalid without decryption.
	query := f.query
	query.Continue = "malformed-token"
	page, err := f.fixture.service.SearchTools(ctx, f.auth, query)
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.Nil(t, page)
	query.Continue = "dek_cursor_default:" + strings.Repeat("A", maxToolSearchCursorBytes+1)
	page, err = f.fixture.service.SearchTools(ctx, f.auth, query)
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.Nil(t, page)

	// A valid envelope with damaged ciphertext cannot be authenticated.
	field, err := encfield.ParseInlineString(f.query.Continue)
	require.NoError(t, err)
	field.Data = "AAAA"
	query.Continue = field.ToInlineString()
	expectToolSearchCursorDecrypt(t, f.fixture, f.cipher, query.Continue)
	page, err = f.fixture.service.SearchTools(ctx, f.auth, query)
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.Nil(t, page)

	// Even correctly encrypted tokens must belong to this search and contain
	// a valid rank position. None of the rejected cases can trigger SQL reads.
	for _, tc := range []struct {
		name   string
		change func(*toolSearchCursor)
	}{
		{"wrong domain", func(c *toolSearchCursor) { c.Purpose = "other:v1" }},
		{"no position", func(c *toolSearchCursor) { c.AfterID = apid.Nil }},
		{"wrong position resource", func(c *toolSearchCursor) { c.AfterID = apid.New(apid.PrefixConnection) }},
		{"zero score for word query", func(c *toolSearchCursor) { c.AfterScore = 0 }},
		{"impossible score", func(c *toolSearchCursor) { c.AfterScore = 100000 }},
		{"unexpected timestamp", func(c *toolSearchCursor) { c.AfterTimestamp = util.ToPtr(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) }},
		{"invalid catalog digest", func(c *toolSearchCursor) { c.CatalogFingerprint = "invalid" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cursor := *valid
			tc.change(&cursor)
			query := f.query
			token, err := pagination.MakeCursor(ctx, f.cipher, cursor)
			require.NoError(t, err)
			query.Continue = token
			field, err := encfield.ParseInlineString(query.Continue)
			require.NoError(t, err)
			f.fixture.encrypt.EXPECT().Decrypt(ctx, field).DoAndReturn(f.cipher.Decrypt)
			page, err := f.fixture.service.SearchTools(ctx, f.auth, query)
			require.ErrorIs(t, err, ErrInvalidArgument)
			require.Nil(t, page)
		})
	}
}

// TestSearchToolsTimestampCursor checks that the date sort key is present,
// continuation follows the requested ordering, and a change to that sort key
// invalidates an outstanding cursor even for an already-emitted Tool.
func TestSearchToolsTimestampCursor(t *testing.T) {
	f := newOrderedToolSearchContinuationFixture(t, util.ToPtr("updated_at desc"))
	ctx := t.Context()
	valid, err := pagination.ParseCursor[toolSearchCursor](ctx, f.cipher, f.query.Continue)
	require.NoError(t, err)
	require.Equal(t, f.entries[1].candidate.Id, valid.AfterID)
	require.NotNil(t, valid.AfterTimestamp)
	require.True(t, f.entries[1].candidate.UpdatedAt.Equal(*valid.AfterTimestamp))

	// A correctly encrypted date cursor still requires its timestamp key.
	malformed := *valid
	malformed.AfterTimestamp = nil
	query := f.query
	query.Continue, err = pagination.MakeCursor(ctx, f.cipher, malformed)
	require.NoError(t, err)
	expectToolSearchCursorDecrypt(t, f.fixture, f.cipher, query.Continue)
	page, err := f.fixture.service.SearchTools(ctx, f.auth, query)
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.Nil(t, page)

	// The genuine cursor resumes with the older matching Tool.
	expectToolSearchCursorDecrypt(t, f.fixture, f.cipher, f.query.Continue)
	f.fixture.db.EXPECT().ListToolCandidates(ctx, f.dbQuery).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{f.entries[0].candidate, f.entries[1].candidate}}, nil)
	expectToolSearchCapture(t, f.fixture, &f.entries[0], true)
	page, err = f.fixture.service.SearchTools(ctx, f.auth, f.query)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, f.entries[0].candidate.Id.String(), page.Items[0].ToolID)
	require.Empty(t, page.Metadata.Continue)

	// A later update to the previously emitted Tool changes its timestamp
	// while leaving its position before the cursor. Reject the stale cursor.
	changed := f.entries[1].candidate
	changed.UpdatedAt = changed.UpdatedAt.Add(time.Second)
	expectToolSearchCursorDecrypt(t, f.fixture, f.cipher, f.query.Continue)
	f.fixture.db.EXPECT().ListToolCandidates(ctx, f.dbQuery).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{f.entries[0].candidate, changed}}, nil)
	expectToolSearchCapture(t, f.fixture, &f.entries[0], true)
	page, err = f.fixture.service.SearchTools(ctx, f.auth, f.query)
	require.ErrorIs(t, err, ErrStaleContinuation)
	require.Nil(t, page)
}

// TestSearchToolsPropagatesCursorDecodeContextErrors preserves the caller's
// cancellation or deadline rather than treating it as malformed cursor data.
func TestSearchToolsPropagatesCursorDecodeContextErrors(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			f := newToolSearchContinuationFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			field, err := encfield.ParseInlineString(f.query.Continue)
			require.NoError(t, err)

			// Cancel the actual request while the decrypt call is in progress, or
			// simulate a dependency returning a wrapped deadline error.
			f.fixture.encrypt.EXPECT().Decrypt(ctx, field).DoAndReturn(func(context.Context, encfield.EncryptedField) ([]byte, error) {
				if cause == context.Canceled {
					cancel()
				}
				return nil, fmt.Errorf("cursor decrypt: %w", cause)
			})
			page, err := f.fixture.service.SearchTools(ctx, f.auth, f.query)
			require.ErrorIs(t, err, cause)
			require.Nil(t, page)
		})
	}
}

// TestSearchToolsRejectsStaleMatchingCatalog ensures catalog changes on even
// an already-emitted, authorized Tool make the continuation stale.
func TestSearchToolsRejectsStaleMatchingCatalog(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*database.ToolCandidate)
	}{
		{"revision", func(c *database.ToolCandidate) { c.ActiveRevision++ }},
		{"source generation", func(c *database.ToolCandidate) { c.SourceGeneration = util.ToPtr(*c.SourceGeneration + 1) }},
		{"keyword metadata", func(c *database.ToolCandidate) { c.Keywords += " other" }},
		{"connection lifecycle", func(c *database.ToolCandidate) { c.ConnectionState = database.ConnectionStateDisabled }},
		{"connector pin", func(c *database.ToolCandidate) { c.ConnectorGeneration++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newToolSearchContinuationFixture(t)
			ctx := t.Context()
			changed := f.entries[0].candidate
			tc.change(&changed)
			expectToolSearchCursorDecrypt(t, f.fixture, f.cipher, f.query.Continue)
			f.fixture.db.EXPECT().ListToolCandidates(ctx, f.dbQuery).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{changed, f.entries[1].candidate}}, nil)
			expectToolSearchCapture(t, f.fixture, &f.entries[1], true)

			// The ranker still examines earlier candidates for catalog membership,
			// then rejects the stale cursor before returning any descriptor.
			page, err := f.fixture.service.SearchTools(ctx, f.auth, f.query)
			require.ErrorIs(t, err, ErrStaleContinuation)
			require.Nil(t, page)
		})
	}
}
