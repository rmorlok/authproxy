package routes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	authservice "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/apredis"
	"github.com/rmorlok/authproxy/internal/database"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/test_utils"
	"github.com/stretchr/testify/require"
)

// resourceEventsNow is when the first group of test events is published.
var resourceEventsNow = time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)

// recordingEventReader records each stream query, and can run a hook after
// one to stand in for something happening while a request is being served.
type recordingEventReader struct {
	resourceEventReader

	// mu guards queries, since waiting requests run concurrently. Read queries
	// directly only when no request is running.
	mu        sync.Mutex
	queries   []database.ResourceEventQuery
	afterList func()
}

func (r *recordingEventReader) ListResourceEvents(ctx context.Context, q database.ResourceEventQuery) ([]database.ResourceEvent, error) {
	r.mu.Lock()
	r.queries = append(r.queries, q)
	r.mu.Unlock()
	events, err := r.resourceEventReader.ListResourceEvents(ctx, q)
	if r.afterList != nil {
		r.afterList()
	}
	return events, err
}

// resourceEventsSetup is a route over a real database.
type resourceEventsSetup struct {
	t        *testing.T
	db       database.DB
	redis    apredis.Client
	routes   *ResourceEventsRoutes
	reader   *recordingEventReader
	router   *gin.Engine
	authUtil *authservice.AuthTestUtil
}

func setupResourceEvents(t *testing.T, window int64) *resourceEventsSetup {
	t.Helper()
	cfg, db := database.MustApplyBlankTestDbConfig(t, nil)
	_, auth, authUtil := authservice.TestAuthServiceWithDb(sconfig.ServiceIdApi, cfg, db)
	_, redis := apredis.MustApplyTestConfig(nil)
	t.Cleanup(func() { _ = redis.Close() })
	routes := NewResourceEventsRoutes(auth, db, redis, test_utils.NewTestLogger())
	t.Cleanup(routes.OnHttpServerShutdown)
	reader := &recordingEventReader{resourceEventReader: db}
	routes.db = reader
	routes.window = window
	router := apgin.ForTest(nil)
	routes.Register(router)
	return &resourceEventsSetup{t: t, db: db, redis: redis, routes: routes, reader: reader, router: router, authUtil: authUtil}
}

// at returns a context whose clock is offset from resourceEventsNow.
func (s *resourceEventsSetup) at(offset time.Duration) context.Context {
	return apctx.WithFixedClock(context.Background(), resourceEventsNow.Add(offset))
}

// createActors creates one actor in each namespace, publishes everything that
// changed at offset, and returns the actors' ids.
func (s *resourceEventsSetup) createActors(offset time.Duration, namespaces ...string) []apid.ID {
	s.t.Helper()
	ctx := s.at(offset)
	var ids []apid.ID
	for _, ns := range namespaces {
		require.NoError(s.t, s.db.EnsureNamespaceByPath(ctx, ns))
		id := apid.New(apid.PrefixActor)
		require.NoError(s.t, s.db.CreateActor(ctx, &database.Actor{Id: id, Namespace: ns, ExternalId: id.String()}))
		ids = append(ids, id)
	}
	claim, err := s.db.ClaimResourceChanges(ctx, 1000, time.Minute)
	require.NoError(s.t, err)
	_, err = s.db.MarkResourceChangesPublished(ctx, claim)
	require.NoError(s.t, err)
	return ids
}

// eventPermission allows listing events in ns, optionally limited to ids.
func eventPermission(ns string, ids ...string) aschema.Permission {
	return aschema.Permission{Namespace: ns, Resources: []string{"resource-events"}, ResourceIds: ids, Verbs: []string{"list"}}
}

// request calls the route as an actor with permissions, restricted further by
// the token when restrictions are given.
func (s *resourceEventsSetup) request(query url.Values, permissions, restrictions []aschema.Permission) *httptest.ResponseRecorder {
	s.t.Helper()
	bearer, err := s.authUtil.GenerateScopedBearerToken(s.t.Context(), "event-reader", "root", permissions, restrictions)
	require.NoError(s.t, err)
	req := httptest.NewRequestWithContext(s.t.Context(), http.MethodGet, "/resource-events?"+query.Encode(), nil)
	req.Header.Set(authservice.JwtHeaderKey, authservice.JwtBearerHeaderVal(bearer))
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	return w
}

// list calls the route with access to every event and requires success.
func (s *resourceEventsSetup) list(query url.Values) schemaapi.ListResourceEventsResponseJson {
	s.t.Helper()
	return s.decode(s.request(query, []aschema.Permission{eventPermission("root.**")}, nil))
}

// decode requires a successful response and returns its page.
func (s *resourceEventsSetup) decode(w *httptest.ResponseRecorder) schemaapi.ListResourceEventsResponseJson {
	s.t.Helper()
	require.Equal(s.t, http.StatusOK, w.Code, w.Body.String())
	var page schemaapi.ListResourceEventsResponseJson
	require.NoError(s.t, json.Unmarshal(w.Body.Bytes(), &page))
	require.NotEmpty(s.t, page.Metadata.Continue)
	return page
}

// requireGone requires a 410 naming oldest as the oldest retained sequence.
func (s *resourceEventsSetup) requireGone(w *httptest.ResponseRecorder, oldest string) {
	s.t.Helper()
	require.Equal(s.t, http.StatusGone, w.Code, w.Body.String())
	var body schemaapi.ResourceEventsGoneResponseJson
	require.NoError(s.t, json.Unmarshal(w.Body.Bytes(), &body))
	require.NotEmpty(s.t, body.Error)
	require.Equal(s.t, oldest, body.OldestSequence)
}

// eventResourceIds returns the id of each event's resource, in order.
func eventResourceIds(page schemaapi.ListResourceEventsResponseJson) []string {
	ids := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		ids = append(ids, item.Resource.ID)
	}
	return ids
}

// sequences returns each event's sequence, in order.
func sequences(page schemaapi.ListResourceEventsResponseJson) []string {
	result := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		result = append(result, item.Metadata.Sequence)
	}
	return result
}

func TestResourceEventsFollowContinue(t *testing.T) {
	const window = 3
	s := setupResourceEvents(t, window)
	s.createActors(0, "root.a", "root.b", "root.a", "root.c", "root.b", "root.a")

	// follow reads from the oldest event until it has caught up.
	follow := func(query url.Values, permissions ...aschema.Permission) (seen, emptyPages []string) {
		t.Helper()
		limit := query.Get("limit")
		for range 100 {
			page := s.decode(s.request(query, permissions, nil))
			seen = append(seen, sequences(page)...)
			if len(page.Items) == 0 {
				emptyPages = append(emptyPages, page.Metadata.Continue)
			}
			if page.Metadata.CaughtUp {
				return seen, emptyPages
			}

			// Every page moves the position, even one with no events.
			require.NotEqual(t, query.Get("continue"), page.Metadata.Continue)
			query = url.Values{"continue": {page.Metadata.Continue}}
			if limit != "" {
				query.Set("limit", limit)
			}
		}
		t.Fatal("the reader never caught up")
		return nil, nil
	}

	bounds, err := s.db.GetResourceEventBounds(t.Context())
	require.NoError(t, err)
	var all []string
	for sequence := int64(1); sequence <= bounds.Head; sequence++ {
		all = append(all, strconv.FormatInt(sequence, 10))
	}
	require.Greater(t, len(all), 2*window)

	// Whether the limit or the window ends a page, every event is seen once and
	// in order.
	for _, limit := range []string{"1", "2", "3", "500"} {
		seen, _ := follow(url.Values{"after": {"0"}, "limit": {limit}}, eventPermission("root.**"))
		require.Equal(t, all, seen, "limit %s", limit)
	}

	// A selective filter returns empty pages on the way to its one match.
	s.reader.queries = nil
	ids := s.createActors(time.Minute, "root.d")
	seen, emptyPages := follow(url.Values{"resourceId": {ids[0].String()}}, eventPermission("root.**"))
	require.Len(t, seen, 1)
	require.NotEmpty(t, emptyPages)

	// So does a narrow grant, whose reader never learns what it skipped.
	seen, emptyPages = follow(url.Values{}, eventPermission("root.d"))
	require.NotEmpty(t, seen)
	require.NotEmpty(t, emptyPages)

	// No request scanned more than one window.
	require.NotEmpty(t, s.reader.queries)
	for _, query := range s.reader.queries {
		require.LessOrEqual(t, query.Through-query.After, int64(window))
	}

	// A saved position keeps working after new events and changed permissions.
	page := s.list(url.Values{"from": {"latest"}})
	require.Empty(t, page.Items)
	require.True(t, page.Metadata.CaughtUp)
	ids = s.createActors(2*time.Minute, "root.a")
	resumed := s.decode(s.request(url.Values{"continue": {page.Metadata.Continue}}, []aschema.Permission{eventPermission("root.a")}, nil))
	require.Equal(t, []string{ids[0].String()}, eventResourceIds(resumed))
}

func TestResourceEventsQueriesOncePerRequest(t *testing.T) {
	s := setupResourceEvents(t, 2)
	s.createActors(0, "root.a", "root.b", "root.c")

	// The window holds no match, and the request returns without reading on.
	s.list(url.Values{"kind": {"Tool"}})
	require.Len(t, s.reader.queries, 1)
}

func TestResourceEventsPermissions(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	ids := s.createActors(0, "root.a", "root.a", "root.b")
	a1, a2, b1 := ids[0].String(), ids[1].String(), ids[2].String()

	// Only the actors matter here, so the namespaces' own events are left out.
	actors := url.Values{"kind": {"Actor"}}
	tests := []struct {
		name         string
		query        url.Values
		permissions  []aschema.Permission
		restrictions []aschema.Permission
		expected     []string
	}{
		{"everything", actors, []aschema.Permission{eventPermission("root.**")}, nil, []string{a1, a2, b1}},
		{"one namespace", actors, []aschema.Permission{eventPermission("root.b")}, nil, []string{b1}},
		{"specific ids", actors, []aschema.Permission{eventPermission("root.**", a2, b1)}, nil, []string{a2, b1}},
		{"token restricts the namespace", actors, []aschema.Permission{eventPermission("root.**")}, []aschema.Permission{eventPermission("root.a")}, []string{a1, a2}},
		{"token restricts the ids", actors, []aschema.Permission{eventPermission("root.**")}, []aschema.Permission{eventPermission("root.**", a1)}, []string{a1}},
		{"namespace filter narrows a grant", url.Values{"kind": {"Actor"}, "namespace": {"root.b"}}, []aschema.Permission{eventPermission("root.**")}, nil, []string{b1}},
		{"namespace filter cannot widen a grant", url.Values{"namespace": {"root.**"}, "kind": {"Actor"}}, []aschema.Permission{eventPermission("root.b")}, nil, []string{b1}},
		{"namespace filter outside a grant", url.Values{"namespace": {"root.a"}}, []aschema.Permission{eventPermission("root.b")}, nil, []string{}},
		{"id filter outside a grant", url.Values{"resourceId": {a1}}, []aschema.Permission{eventPermission("root.b")}, nil, []string{}},
		{"id grants leave out namespace events", url.Values{}, []aschema.Permission{eventPermission("root.**", a1)}, nil, []string{a1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page := s.decode(s.request(tt.query, tt.permissions, tt.restrictions))
			require.Equal(t, tt.expected, eventResourceIds(page))
			require.True(t, page.Metadata.CaughtUp)
		})
	}

	t.Run("access to the resources is not access to their events", func(t *testing.T) {
		w := s.request(url.Values{}, []aschema.Permission{{Namespace: "root.**", Resources: []string{"actors"}, Verbs: []string{"list", "get"}}}, nil)
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	})

	t.Run("requires authentication", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/resource-events", nil))
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})
}

func TestResourceEventsFiltersAndContent(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	id := s.createActors(0, "root.a")[0]

	// Kinds ignore case, and an event keeps all of its changes when only one
	// of them matched.
	page := s.list(url.Values{"kind": {"actor"}, "changes": {"created", "deleted"}})
	require.Len(t, page.Items, 1)
	event := page.Items[0]
	require.Equal(t, meta.NewTypeMeta("ResourceEventList"), page.TypeMeta)
	require.Equal(t, meta.NewTypeMeta(schemaapi.ResourceEventKind), event.TypeMeta)
	require.Equal(t, meta.ObjectReference{APIVersion: meta.APIVersionV1Alpha1, Kind: "Actor", ID: id.String(), Namespace: "root.a"}, event.Resource)
	require.Contains(t, event.Changes, schemaapi.ResourceEventChangeCreated)
	require.True(t, resourceEventsNow.Equal(event.Metadata.PublishedAt))
	require.Nil(t, event.Actor)

	// A namespace is found and identified by its path.
	page = s.list(url.Values{"resourceId": {"root.a"}})
	require.NotEmpty(t, page.Items)
	for _, item := range page.Items {
		require.Equal(t, meta.ObjectReference{APIVersion: meta.APIVersionV1Alpha1, Kind: "Namespace", ID: "root.a"}, item.Resource)
	}

	// Filters that match nothing return an empty list, not null.
	require.Empty(t, s.list(url.Values{"changes": {"deleted"}}).Items)
	require.Empty(t, s.list(url.Values{"actorId": {id.String()}}).Items)
	require.Contains(t, s.request(url.Values{"changes": {"deleted"}}, []aschema.Permission{eventPermission("root.**")}, nil).Body.String(), `"items":[]`)

	// The actor that made a change is included when there was one.
	converted := resourceEventToJson(database.ResourceEvent{
		Sequence: 1<<53 + 1,
		ResourceChangeRecord: database.ResourceChangeRecord{
			Kind: database.ResourceChangeKindToolSet, ResourceId: "tst_1", Namespace: "root", Aspects: database.ResourceChangeAspectSpec, ActorId: id,
		},
	})
	require.Equal(t, "9007199254740993", converted.Metadata.Sequence)
	require.Equal(t, meta.Kind("ToolSet"), converted.Resource.Kind)
	require.Equal(t, id.String(), converted.Actor.ID)
}

func TestResourceEventsStart(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)

	// An empty stream returns a usable position.
	empty := s.list(url.Values{})
	require.Empty(t, empty.Items)
	require.Equal(t, "0", empty.Metadata.Head)
	require.True(t, empty.Metadata.CaughtUp)

	s.createActors(0, "root.a")
	firstHead := s.list(url.Values{}).Metadata.Head
	later := s.createActors(time.Hour, "root.a")

	// A time starts at the first event published then, in any offset.
	since := resourceEventsNow.Add(30 * time.Minute).In(time.FixedZone("", 3600)).Format(time.RFC3339)
	require.Equal(t, []string{later[0].String()}, eventResourceIds(s.list(url.Values{"from": {since}})))

	// A sequence starts after it.
	require.Equal(t, []string{later[0].String()}, eventResourceIds(s.list(url.Values{"after": {firstHead}})))

	// The newest position and a time after every event both start at the head.
	for _, from := range []string{"latest", resourceEventsNow.Add(24 * time.Hour).Format(time.RFC3339)} {
		page := s.list(url.Values{"from": {from}})
		require.Empty(t, page.Items)
		require.True(t, page.Metadata.CaughtUp)
	}

	// The position from the empty stream sees everything published since.
	require.Equal(t, sequences(s.list(url.Values{})), sequences(s.list(url.Values{"continue": {empty.Metadata.Continue}})))
}

func TestResourceEventsGone(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	all := []aschema.Permission{eventPermission("root.**")}
	start := s.list(url.Values{}).Metadata.Continue
	s.createActors(0, "root.a")
	s.createActors(2*time.Hour, "root.b")
	secondGroup := s.list(url.Values{"from": {resourceEventsNow.Add(time.Hour).Format(time.RFC3339)}})
	oldest := secondGroup.Items[0].Metadata.Sequence

	// Retention that runs while a request is reading is still noticed.
	s.reader.afterList = func() {
		_, err := s.db.PurgeResourceEvents(t.Context(), resourceEventsNow.Add(time.Hour))
		require.NoError(t, err)
	}
	s.requireGone(s.request(url.Values{"continue": {start}}, all, nil), oldest)
	s.reader.afterList = nil

	// Positions before the oldest retained event have missed some.
	s.requireGone(s.request(url.Values{"continue": {start}}, all, nil), oldest)
	s.requireGone(s.request(url.Values{"after": {"1"}}, all, nil), oldest)

	// The position just before it has not, and neither has a fresh start.
	parsed, err := strconv.Atoi(oldest)
	require.NoError(t, err)
	require.Equal(t, sequences(secondGroup), sequences(s.list(url.Values{"after": {strconv.Itoa(parsed - 1)}})))
	require.Equal(t, sequences(secondGroup), sequences(s.list(url.Values{"after": {"0"}})))

	// A position past the head belongs to some other stream.
	s.requireGone(s.request(url.Values{"after": {"1000000"}}, all, nil), oldest)
}

func TestResourceEventsInvalidRequests(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	valid := s.list(url.Values{}).Metadata.Continue
	backward := s.list(url.Values{"before": {"latest"}}).Metadata.Continue
	encoded := func(content string) string { return base64.RawURLEncoding.EncodeToString([]byte(content)) }
	tooMany := make([]string, resourceEventMaxFilterIds+1)
	for i := range tooMany {
		tooMany[i] = "act_" + strconv.Itoa(i)
	}

	for name, query := range map[string]url.Values{
		"limit too low":                 {"limit": {"0"}},
		"limit too high":                {"limit": {"501"}},
		"after not a number":            {"after": {"abc"}},
		"after negative":                {"after": {"-1"}},
		"from not a time":               {"from": {"yesterday"}},
		"after with from":               {"after": {"1"}, "from": {"latest"}},
		"before not a number":           {"before": {"abc"}},
		"before zero":                   {"before": {"0"}},
		"before empty":                  {"before": {""}},
		"before with after":             {"before": {"latest"}, "after": {"0"}},
		"before with from":              {"before": {"latest"}, "from": {"latest"}},
		"before with wait":              {"before": {"latest"}, "wait": {"1s"}},
		"unknown kind":                  {"kind": {"Widget"}},
		"unknown change":                {"changes": {"renamed"}},
		"invalid namespace":             {"namespace": {"nope"}},
		"empty namespace":               {"namespace": {""}},
		"invalid resource id":           {"resourceId": {"nope"}},
		"empty resource id":             {"resourceId": {""}},
		"empty actor id":                {"actorId": {""}},
		"empty actor id among others":   {"actorId": {"act_1", ""}},
		"empty kind":                    {"kind": {""}},
		"empty change":                  {"changes": {""}},
		"empty after":                   {"after": {""}},
		"empty from":                    {"from": {""}},
		"actor id of another kind":      {"actorId": {"cxn_1"}},
		"too many resource ids":         {"resourceId": tooMany},
		"too many actor ids":            {"actorId": tooMany},
		"wait not a duration":           {"wait": {"soon"}},
		"wait without a unit":           {"wait": {"5"}},
		"wait empty":                    {"wait": {""}},
		"wait negative":                 {"wait": {"-1s"}},
		"wait too long":                 {"wait": {"31s"}},
		"continue with a filter":        {"continue": {valid}, "kind": {"Actor"}},
		"continue with after":           {"continue": {valid}, "after": {"0"}},
		"continue with before":          {"continue": {valid}, "before": {"latest"}},
		"continue backward with wait":   {"continue": {backward}, "wait": {"1s"}},
		"continue mixing directions":    {"continue": {encoded(`{"v":1,"after":1,"before":1}`)}},
		"continue backward negative":    {"continue": {encoded(`{"v":1,"before":-1}`)}},
		"continue not a token":          {"continue": {"%%%"}},
		"continue empty":                {"continue": {""}},
		"continue of another version":   {"continue": {encoded(`{"v":2,"after":0}`)}},
		"continue with a bad position":  {"continue": {encoded(`{"v":1,"after":-1}`)}},
		"continue with empty namespace": {"continue": {valid}, "namespace": {""}},
		"continue holding an empty one": {"continue": {encoded(`{"v":1,"after":0,"filters":{"namespace":""}}`)}},
		"continue with an invalid kind": {"continue": {encoded(`{"v":1,"after":0,"filters":{"kinds":["Widget"]}}`)}},
	} {
		t.Run(name, func(t *testing.T) {
			w := s.request(query, []aschema.Permission{eventPermission("root.**")}, nil)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		})
	}
}

// TestResourceEventNamesCoverEveryChange fails when a kind or aspect is added
// to the outbox without a public name here.
func TestResourceEventNamesCoverEveryChange(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "../database/resource_change.go", nil, 0)
	require.NoError(t, err)

	// Count the exported constants declared for each.
	var kinds, aspects int
	ast.Inspect(file, func(node ast.Node) bool {
		spec, ok := node.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for _, name := range spec.Names {
			switch {
			case strings.HasPrefix(name.Name, "ResourceChangeKind"):
				kinds++
			case strings.HasPrefix(name.Name, "ResourceChangeAspect"):
				aspects++
			}
		}
		return true
	})
	require.Len(t, resourceEventKinds, kinds)
	require.Len(t, resourceEventAspects, aspects)
}
