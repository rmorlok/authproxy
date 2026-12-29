package routes

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/stretchr/testify/require"
)

// followBack reads newest first from the head until the oldest retained event,
// and returns the sequences seen and how many pages were empty.
func (s *resourceEventsSetup) followBack(query url.Values, permissions ...aschema.Permission) (seen []string, empty int) {
	s.t.Helper()
	query.Set("before", "latest")
	limit := query.Get("limit")
	for range 100 {
		page := s.decode(s.request(query, permissions, nil))
		seen = append(seen, sequences(page)...)
		if len(page.Items) == 0 {
			empty++
		}
		if page.Metadata.CaughtUp {
			return seen, empty
		}

		// Every page moves the position, even one with no events.
		require.NotEqual(s.t, query.Get("continue"), page.Metadata.Continue)
		query = url.Values{"continue": {page.Metadata.Continue}}
		if limit != "" {
			query.Set("limit", limit)
		}
	}
	s.t.Fatal("the reader never reached the oldest event")
	return nil, 0
}

func TestResourceEventsBefore(t *testing.T) {
	const window = 3
	s := setupResourceEvents(t, window)

	// An empty stream has no history, and is at its end at once.
	page := s.list(url.Values{"before": {"latest"}})
	require.Empty(t, page.Items)
	require.True(t, page.Metadata.CaughtUp)

	first := s.createActors(0, "root.a")[0]
	s.createActors(time.Minute, "root.b", "root.a", "root.c", "root.b", "root.a")
	bounds, err := s.db.GetResourceEventBounds(t.Context())
	require.NoError(t, err)
	require.Greater(t, bounds.Head, int64(2*window))
	var all []string
	for sequence := bounds.Head; sequence >= 1; sequence-- {
		all = append(all, strconv.FormatInt(sequence, 10))
	}

	// Whether the limit or the window ends a page, every event is seen once,
	// newest first.
	s.reader.queries = nil
	for _, limit := range []string{"1", "2", "3", "500"} {
		seen, _ := s.followBack(url.Values{"limit": {limit}}, eventPermission("root.**"))
		require.Equal(t, all, seen, "limit %s", limit)
	}

	// An old resource is reached through empty pages, not one long scan.
	seen, empty := s.followBack(url.Values{"resourceId": {first.String()}}, eventPermission("root.**"))
	require.Len(t, seen, 1)
	require.NotZero(t, empty)
	for _, query := range s.reader.queries {
		require.LessOrEqual(t, query.Through-query.After, int64(window))
	}

	// A sequence starts just below it.
	page = s.list(url.Values{"before": {"3"}})
	require.Equal(t, []string{"2", "1"}, sequences(page))
	require.True(t, page.Metadata.CaughtUp)

	// Events published while paging back don't shift the next page.
	page = s.list(url.Values{"before": {"latest"}, "limit": {"2"}})
	require.Equal(t, all[:2], sequences(page))
	s.createActors(2*time.Minute, "root.a")
	page = s.list(url.Values{"continue": {page.Metadata.Continue}, "limit": {"2"}})
	require.Equal(t, all[2:4], sequences(page))
}

func TestResourceEventsBeforeRetention(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	all := []aschema.Permission{eventPermission("root.**")}
	s.createActors(0, "root.a", "root.b")
	s.createActors(2*time.Hour, "root.c")
	page := s.list(url.Values{"before": {"latest"}, "limit": {"1"}})
	require.False(t, page.Metadata.CaughtUp)

	// Purging the older group just ends the history sooner.
	_, err := s.db.PurgeResourceEvents(t.Context(), resourceEventsNow.Add(time.Hour))
	require.NoError(t, err)
	retained := sequences(s.list(url.Values{}))
	slices.Reverse(retained)
	rest := s.list(url.Values{"continue": {page.Metadata.Continue}})
	require.Equal(t, retained, append(sequences(page), sequences(rest)...))
	require.True(t, rest.Metadata.CaughtUp)

	// A position that retention has passed is at the end, not an error.
	page = s.list(url.Values{"before": {"1"}})
	require.Empty(t, page.Items)
	require.True(t, page.Metadata.CaughtUp)

	// A position past the head belongs to some other stream.
	s.requireGone(s.request(url.Values{"before": {"1000000"}}, all, nil), retained[len(retained)-1])
}

func TestResourceEventsPermitted(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	ids := s.createActors(0, "root.a", "root.b")
	a, b := ids[0].String(), ids[1].String()
	missing := apid.New(apid.PrefixActor).String()

	for _, tt := range []struct {
		name       string
		query      url.Values
		permission aschema.Permission
		permitted  bool
	}{
		{"no filters", url.Values{}, eventPermission("root.a"), true},
		// The namespace filter alone can leave nothing the caller may see.
		{"only another namespace", url.Values{"namespace": {"root.b"}}, eventPermission("root.a"), false},
		{"resource inside the grant", url.Values{"namespace": {"root.a"}, "resourceId": {a}}, eventPermission("root.a"), true},
		// Nothing was recorded, but the caller could see it if it were.
		{"resource with no events", url.Values{"namespace": {"root.a"}, "resourceId": {missing}}, eventPermission("root.a"), true},
		{"resource in another namespace", url.Values{"namespace": {"root.b"}, "resourceId": {b}}, eventPermission("root.a"), false},
		{"id in the grant", url.Values{"resourceId": {a}}, eventPermission("root.**", a), true},
		{"id not in the grant", url.Values{"resourceId": {b}}, eventPermission("root.**", a), false},
		{"one of several ids in the grant", url.Values{"resourceId": {b, a}}, eventPermission("root.**", a), true},
		{"namespace in the grant", url.Values{"resourceId": {"root.a"}}, eventPermission("root.a"), true},
		{"namespace outside the grant", url.Values{"resourceId": {"root.b"}}, eventPermission("root.a"), false},
		{"namespace with a grant limited to ids", url.Values{"resourceId": {"root.a"}}, eventPermission("root.**", a), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The answer is the same in both directions.
			for _, before := range []bool{false, true} {
				if before {
					tt.query.Set("before", "latest")
				}
				w := s.request(tt.query, []aschema.Permission{tt.permission}, nil)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				page := s.decode(w)
				require.Equal(t, tt.permitted, page.Metadata.Permitted)
				if !tt.permitted {
					require.Empty(t, page.Items)
				}
			}
		})
	}
}
