package core

import (
	"strings"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/stretchr/testify/require"
)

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
	got, err := svc.rankToolCandidates(ctx, auth, "calendar", selector, 1, nil)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, later, got[0].candidate)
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
	description := newToolScanCandidate("root.product.owner", connectionID, verb)
	description.Id, description.Name = "tol_000000000000003", "events"
	description.Description = "Find the daILY café reports."
	prefix := newToolScanCandidate("root.product.owner", connectionID, verb)
	prefix.Id, prefix.Name, prefix.Description = "tol_000000000000004", "dailyish-reports", "Find a café."
	exact := newToolScanCandidate("root.product.owner", connectionID, verb)
	exact.Id, exact.Name, exact.Description = "tol_000000000000005", "daily-reports", "Find a café."
	partial := newToolScanCandidate("root.product.owner", connectionID, verb)
	partial.Id, partial.Name = "tol_000000000000006", "daily-reports"
	long := newToolScanCandidate("root.product.owner", connectionID, verb)
	long.Id, long.Name = "tol_000000000000007", "daily-reports"
	long.Description = strings.Repeat("x", maxToolSearchDescriptionBytes) + " Café"
	page := database.ToolCandidatePage{
		Items: []database.ToolCandidate{reserved, labels, description, prefix, exact, partial, long},
	}
	db.EXPECT().ListToolCandidates(ctx, toolScanQueryForTest("", verb)).Return(page, nil)

	// Case and punctuation are normalized. Whole words score above prefixes in
	// the same field, and matches beyond the description budget are ignored.
	got, err := svc.rankToolCandidates(ctx, auth, " DAILY, CAFÉ/reports daILy! ", "", 6, nil)
	require.NoError(t, err)
	require.Len(t, got, 4)
	require.Equal(t, exact.Id, got[0].candidate.Id)
	require.Equal(t, prefix.Id, got[1].candidate.Id)
	require.Equal(t, description.Id, got[2].candidate.Id)
	require.Equal(t, labels.Id, got[3].candidate.Id)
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
	got, err := svc.rankToolCandidates(ctx, auth, "calendar", "", 2, nil)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, best.Id, got[0].candidate.Id)
	require.Equal(t, first.Id, got[1].candidate.Id)
	require.Equal(t, first.Id, got[1].position.id)
	next, err := svc.rankToolCandidates(ctx, auth, "calendar", "", 2, &got[1].position)
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, second.Id, next[0].candidate.Id)
	listed, err := svc.rankToolCandidates(ctx, auth, " \t", "", 2, nil)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	require.Equal(t, first.Id, listed[0].candidate.Id)
	require.Equal(t, second.Id, listed[1].candidate.Id)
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
			_, err := svc.rankToolCandidates(t.Context(), auth, tc.query, "", tc.limit, nil)
			require.ErrorIs(t, err, ErrInvalidArgument)
		})
	}

	// A punctuation-only query produces no result without reading candidates.
	got, err := svc.rankToolCandidates(ctx, auth, "!,?", "", api.MaxToolSearchLimit+1, nil)
	require.NoError(t, err)
	require.Empty(t, got)
	_, err = svc.rankToolCandidates(ctx, auth, "!,?", "provider in (", 1, nil)
	require.Error(t, err)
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
