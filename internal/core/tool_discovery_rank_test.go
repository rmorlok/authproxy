package core

import (
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

// projectRankedToolForTest converts candidate metadata into a usage descriptor
// without testing the database hydration or readiness policies.
func projectRankedToolForTest(candidate database.ToolCandidate) (*api.ToolDescriptor, error) {
	return &api.ToolDescriptor{
		ToolID: candidate.Id.String(), Revision: candidate.ActiveRevision,
		Name: string(candidate.Name), Description: candidate.Description,
	}, nil
}

// TestRankToolCandidatesChecksAllAuthorizedBatches verifies early lower-ranked
// hits and denied exact matches cannot crowd out better matches on later pages.
func TestRankToolCandidatesChecksAllAuthorizedBatches(t *testing.T) {
	const verb, selector = "tool:calendar.lookup", "env=production"
	ctx := t.Context()
	svc, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
	connectionID := apid.New(apid.PrefixConnection)
	token := toolInvocationGrant(verb)
	token[0].ResourceIds = []string{connectionID.String()}
	auth := toolInvocationAuth(toolInvocationGrant(verb), token)

	// An exact name on a different connection is denied by the JWT. An allowed
	// match in the description appears before a stronger allowed name match.
	denied := newToolScanCandidate("root.product.owner", apid.New(apid.PrefixConnection), verb)
	denied.Id, denied.Name = "tol_000000000000001", "calendar"
	early := newToolScanCandidate("root.product.owner", connectionID, verb)
	early.Id, early.Name = "tol_000000000000002", "events"
	later := newToolScanCandidate("root.product.owner", connectionID, verb)
	later.Id, later.Name = "tol_000000000000003", "calendar-events"
	first := database.ToolCandidatePage{Items: []database.ToolCandidate{denied, early}, Cursor: "continue"}
	last := database.ToolCandidatePage{Items: []database.ToolCandidate{later}}
	query := toolScanQueryForTest(selector, verb)
	gomock.InOrder(
		db.EXPECT().ListToolCandidates(ctx, query).Return(first, nil),
		db.EXPECT().ListToolCandidatesFromCursor(ctx, first.Cursor).Return(last, nil),
	)

	// Only the strongest authorized match occupies the one retained slot.
	got, err := svc.rankToolCandidates(ctx, auth, api.ToolSearchQuery{Query: "calendar", LabelSelector: selector}, 1, nil, projectRankedToolForTest)
	require.NoError(t, err)
	require.Len(t, got.items, 1)
	require.Equal(t, later.Id.String(), got.items[0].descriptor.ToolID)
}

// TestRankToolCandidatesMatchesSearchFields checks term normalization, field
// order, prefix matches, and exclusion of reserved labels and partial matches.
func TestRankToolCandidatesMatchesSearchFields(t *testing.T) {
	const verb = "tool:calendar.lookup"
	ctx := t.Context()
	svc, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
	connectionID := apid.New(apid.PrefixConnection)
	auth := toolInvocationAuth(toolInvocationGrant(verb), nil)

	// Candidate IDs put the weakest matches first. A distinct query term must
	// match somewhere in the candidate, even when spread across label fields.
	reserved := newToolScanCandidate("root.product.owner", connectionID, verb)
	reserved.Id, reserved.Name = "tol_000000000000001", "events"
	reserved.Description = "Find a café."
	reserved.Labels = database.Labels{"apxy/cxn/-/name": "daily-reports"}
	labels := newToolScanCandidate("root.product.owner", connectionID, verb)
	labels.Id, labels.Name = "tol_000000000000002", "events"
	labels.Description = "Find a café."
	labels.Labels = database.Labels{"daily": "reports"}
	keywordPrefix := newToolScanCandidate("root.product.owner", connectionID, verb)
	keywordPrefix.Id, keywordPrefix.Name = "tol_000000000000003", "events"
	keywordPrefix.Description = "Find a café."
	keywordPrefix.Keywords = "dailyish, reports"
	keywords := newToolScanCandidate("root.product.owner", connectionID, verb)
	keywords.Id, keywords.Name = "tol_000000000000004", "events"
	keywords.Description = "Find a café."
	keywords.Keywords = "DAILY, reports"
	description := newToolScanCandidate("root.product.owner", connectionID, verb)
	description.Id, description.Name = "tol_000000000000005", "events"
	description.Description = "Find the daILY café reports."
	prefix := newToolScanCandidate("root.product.owner", connectionID, verb)
	prefix.Id, prefix.Name, prefix.Description = "tol_000000000000006", "dailyish-reports", "Find a café."
	exact := newToolScanCandidate("root.product.owner", connectionID, verb)
	exact.Id, exact.Name, exact.Description = "tol_000000000000007", "daily-reports", "Find a café."
	partial := newToolScanCandidate("root.product.owner", connectionID, verb)
	partial.Id, partial.Name = "tol_000000000000008", "daily-reports"
	long := newToolScanCandidate("root.product.owner", connectionID, verb)
	long.Id, long.Name = "tol_000000000000009", "daily-reports"
	long.Description = strings.Repeat("x", maxToolSearchDescriptionBytes) + " Café"
	page := database.ToolCandidatePage{
		Items: []database.ToolCandidate{reserved, labels, keywordPrefix, keywords, description, prefix, exact, partial, long},
	}
	db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(page, nil)

	// Case and punctuation are normalized. Whole words score above prefixes in
	// the same field, and matches beyond the description budget are ignored.
	query := api.ToolSearchQuery{Query: " DAILY, CAFÉ/reports daILy! "}
	got, err := svc.rankToolCandidates(ctx, auth, query, 9, nil, projectRankedToolForTest)
	require.NoError(t, err)
	require.Len(t, got.items, 6)
	require.Equal(t, exact.Id.String(), got.items[0].descriptor.ToolID)
	require.Equal(t, prefix.Id.String(), got.items[1].descriptor.ToolID)
	require.Equal(t, description.Id.String(), got.items[2].descriptor.ToolID)
	require.Equal(t, keywords.Id.String(), got.items[3].descriptor.ToolID)
	require.Equal(t, keywordPrefix.Id.String(), got.items[4].descriptor.ToolID)
	require.Equal(t, labels.Id.String(), got.items[5].descriptor.ToolID)
}

// TestRankToolCandidatesToolSetFilterRequiresGrant checks ToolSet and label
// filters are passed to the database without bypassing the Tool connection ACL.
func TestRankToolCandidatesToolSetFilterRequiresGrant(t *testing.T) {
	const verb, selector = "tool:calendar.lookup", "env=production"
	ctx := t.Context()
	svc, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
	toolSetID := apid.New(apid.PrefixToolSet)
	connectionID := apid.New(apid.PrefixConnection)
	token := toolInvocationGrant(verb)
	token[0].ResourceIds = []string{connectionID.String()}
	auth := toolInvocationAuth(toolInvocationGrant(verb), token)

	// Both candidates belong to the selected ToolSet and match the selector,
	// but only one is on a connection permitted by the JWT.
	allowed := newToolScanCandidate("root.product.owner", connectionID, verb)
	denied := newToolScanCandidate("root.product.owner", apid.New(apid.PrefixConnection), verb)
	allowed.ToolSetId, denied.ToolSetId = toolSetID, toolSetID
	allowed.Labels, denied.Labels = database.Labels{"env": "production"}, database.Labels{"env": "production"}
	expected := toolScanQueryForTest(selector, verb)
	expected.ToolSetId = toolSetID
	db.EXPECT().ListToolCandidates(ctx, expected).Return(database.ToolCandidatePage{Items: []database.ToolCandidate{allowed, denied}}, nil)

	// A Tool invocation grant is enough to discover the matching permitted Tool.
	query := api.ToolSearchQuery{ToolSetID: toolSetID.String(), LabelSelector: selector}
	got, err := svc.rankToolCandidates(ctx, auth, query, 2, nil, projectRankedToolForTest)
	require.NoError(t, err)
	require.Len(t, got.items, 1)
	require.Equal(t, allowed.Id.String(), got.items[0].descriptor.ToolID)
}

// TestRankToolCandidatesResumesAfterRankPosition checks that score ties break
// by Tool ID and pagination advances past the whole rank key.
func TestRankToolCandidatesResumesAfterRankPosition(t *testing.T) {
	const verb = "tool:calendar.lookup"
	ctx := t.Context()
	svc, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
	connectionID := apid.New(apid.PrefixConnection)
	auth := toolInvocationAuth(toolInvocationGrant(verb), nil)

	// With query terms the higher-ranked name sorts before the lower Tool IDs.
	first := newToolScanCandidate("root.product.owner", connectionID, verb)
	first.Id, first.Name = "tol_00000000000000Z", "events"
	second := newToolScanCandidate("root.product.owner", connectionID, verb)
	second.Id, second.Name = "tol_00000000000000a", "events"
	best := newToolScanCandidate("root.product.owner", connectionID, verb)
	best.Id, best.Name = "tol_00000000000000z", "calendar"
	// Simulate a database collation that orders lowercase before uppercase.
	page := database.ToolCandidatePage{Items: []database.ToolCandidate{second, first, best}}
	db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(page, nil).Times(3)

	// The third match falls after the cursor even though it scores the same as
	// the preceding result. An empty query simply lists candidates by ID.
	query := api.ToolSearchQuery{Query: "calendar"}
	got, err := svc.rankToolCandidates(ctx, auth, query, 2, nil, projectRankedToolForTest)
	require.NoError(t, err)
	require.Len(t, got.items, 2)
	require.Equal(t, best.Id.String(), got.items[0].descriptor.ToolID)
	require.Equal(t, first.Id.String(), got.items[1].descriptor.ToolID)
	require.Equal(t, first.Id, got.items[1].position.id)
	next, err := svc.rankToolCandidates(ctx, auth, query, 2, &got.items[1].position, projectRankedToolForTest)
	require.NoError(t, err)
	require.Len(t, next.items, 1)
	require.Equal(t, second.Id.String(), next.items[0].descriptor.ToolID)
	listed, err := svc.rankToolCandidates(ctx, auth, api.ToolSearchQuery{Query: " \t"}, 2, nil, projectRankedToolForTest)
	require.NoError(t, err)
	require.Len(t, listed.items, 2)
	require.Equal(t, first.Id.String(), listed.items[0].descriptor.ToolID)
	require.Equal(t, second.Id.String(), listed.items[1].descriptor.ToolID)
}

// TestRankToolCandidatesOrdersPages verifies ordering independently of the
// database scan order, including ties and continuation in both directions.
func TestRankToolCandidatesOrdersPages(t *testing.T) {
	const verb = "tool:calendar.lookup"
	for _, tc := range []struct {
		order string
		want  []int
	}{
		{"id asc", []int{0, 1, 2}},
		{"id desc", []int{2, 1, 0}},
		{"created_at asc", []int{1, 2, 0}},
		{"created_at desc", []int{0, 2, 1}},
		{"updated_at asc", []int{0, 2, 1}},
		{"updated_at desc", []int{1, 2, 0}},
		{"relevance asc", []int{0, 1, 2}},
		{"relevance desc", []int{2, 0, 1}},
	} {
		t.Run(tc.order, func(t *testing.T) {
			ctx := t.Context()
			svc, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
			connectionID := apid.New(apid.PrefixConnection)
			auth := toolInvocationAuth(toolInvocationGrant(verb), nil)
			base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			older, newer := base, base.Add(time.Hour)

			// Date ties straddle the page boundary in at least one direction.
			// Relevance also ties for the first two IDs, but not the last.
			first := newToolScanCandidate("root.product.owner", connectionID, verb)
			first.Id, first.Name = "tol_00000000000000Z", "events"
			first.CreatedAt, first.UpdatedAt = newer, newer
			second := newToolScanCandidate("root.product.owner", connectionID, verb)
			second.Id, second.Name = "tol_00000000000000a", "events"
			second.CreatedAt, second.UpdatedAt = older, newer.Add(time.Hour)
			third := newToolScanCandidate("root.product.owner", connectionID, verb)
			third.Id, third.Name = "tol_00000000000000z", "calendar"
			third.CreatedAt, third.UpdatedAt = older, newer
			nonmatch := newToolScanCandidate("root.product.owner", connectionID, verb)
			nonmatch.Id, nonmatch.Description = "tol_00000000000000A", "Read an unrelated item."
			nonmatch.CreatedAt, nonmatch.UpdatedAt = older, newer
			matches := []database.ToolCandidate{first, second, third}
			page := database.ToolCandidatePage{Items: []database.ToolCandidate{second, nonmatch, first, third}}
			db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(page, nil).Times(2)

			// Search always filters nonmatches, even when ordering by metadata.
			query := api.ToolSearchQuery{Query: "calendar", OrderBy: util.ToPtr(tc.order)}
			got, err := svc.rankToolCandidates(ctx, auth, query, 2, nil, projectRankedToolForTest)
			require.NoError(t, err)
			require.Len(t, got.items, 2)
			require.Equal(t, matches[tc.want[0]].Id.String(), got.items[0].descriptor.ToolID)
			require.Equal(t, matches[tc.want[1]].Id.String(), got.items[1].descriptor.ToolID)

			// Continue from the complete sort key of the second item without
			// repeating a tied item or skipping the remaining candidate.
			next, err := svc.rankToolCandidates(ctx, auth, query, 2, &got.items[1].position, projectRankedToolForTest)
			require.NoError(t, err)
			require.Len(t, next.items, 1)
			require.Equal(t, matches[tc.want[2]].Id.String(), next.items[0].descriptor.ToolID)
		})
	}
}

// TestRankToolCandidatesValidatesBounds checks that invalid queries fail before
// reading candidates and punctuation alone cannot opt into an inventory list.
func TestRankToolCandidatesValidatesBounds(t *testing.T) {
	const verb = "tool:calendar.lookup"
	ctx := t.Context()
	svc, _, _, _, _, _ := FullMockService(t, gomock.NewController(t))
	auth := toolInvocationAuth(toolInvocationGrant(verb), nil)

	// No database reads are expected for unsupported query sizes or limits.
	for _, tc := range []struct {
		name  string
		query string
		limit int
	}{
		{"over byte limit", strings.Repeat("é", 257), 1},
		{"over term limit", "a b c d e f g h i j k l m n o p q", 1},
		{"invalid UTF-8", "\xff", 1},
		{"zero limit", "", 0},
		{"over limit", "", api.MaxToolSearchLimit + 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.rankToolCandidates(t.Context(), auth, api.ToolSearchQuery{Query: tc.query}, tc.limit, nil, projectRankedToolForTest)
			require.ErrorIs(t, err, ErrInvalidArgument)
		})
	}

	// A punctuation-only query produces no result without reading candidates.
	got, err := svc.rankToolCandidates(ctx, auth, api.ToolSearchQuery{Query: "!,?"}, api.MaxToolSearchLimit+1, nil, projectRankedToolForTest)
	require.NoError(t, err)
	require.Empty(t, got.items)
	_, err = svc.rankToolCandidates(ctx, auth, api.ToolSearchQuery{Query: "!,?", LabelSelector: "provider in ("}, 1, nil, projectRankedToolForTest)
	require.Error(t, err)
	_, err = svc.rankToolCandidates(ctx, auth, api.ToolSearchQuery{Query: "!,?", ToolSetID: apid.New(apid.PrefixTool).String()}, 1, nil, projectRankedToolForTest)
	require.ErrorIs(t, err, ErrInvalidArgument)
}

// TestScoreToolCandidateDropsTruncatedDescriptionWord ensures the description
// budget cannot turn a partial Unicode word into a search hit.
func TestScoreToolCandidateDropsTruncatedDescriptionWord(t *testing.T) {
	// The byte boundary falls inside é. The preceding complete word still
	// matches, while the retained bytes of café cannot satisfy a prefix query.
	candidate := database.ToolCandidate{
		Description: strings.Repeat(" ", maxToolSearchDescriptionBytes-len("lookup caf")-1) + "lookup café",
	}
	_, matches := scoreToolCandidate(candidate, []string{"lookup"})
	require.True(t, matches)
	_, matches = scoreToolCandidate(candidate, []string{"caf"})
	require.False(t, matches)
}
