package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/stretchr/testify/require"
)

// toolSetTemplate returns one explicit HTTP Tool template with the given key.
func toolSetTemplate(key, url string) map[string]any {
	return map[string]any{
		"key": key,
		"spec": map[string]any{
			"description": "List calendars available to this account.",
			"verbs":       []string{"tool:calendar.list"},
			"inputSchema": map[string]any{"type": "object"},
			"proxyHttp":   map[string]any{"method": "GET", "url": url},
		},
	}
}

// toolSetDefinition wraps templates in an explicit-source definition.
func toolSetDefinition(templates ...map[string]any) map[string]any {
	if templates == nil {
		templates = []map[string]any{}
	}
	return map[string]any{"source": map[string]any{"explicit": map[string]any{"tools": templates}}}
}

// toolSetBody returns a valid create request with a match-all selector.
func toolSetBody(namespace, name, desiredState string) map[string]any {
	spec := map[string]any{
		"connectionSelector": map[string]any{"matchLabels": map[string]string{}},
		"definition":         toolSetDefinition(toolSetTemplate("list-calendars", "https://{{cfg.apiHost}}/v1/calendars")),
	}
	if desiredState != "" {
		spec["release"] = map[string]any{"desiredState": desiredState}
	}
	return map[string]any{
		"apiVersion": string(meta.APIVersionV1Alpha1),
		"kind":       string(toolsetschema.ToolSetKind),
		"metadata":   map[string]any{"namespace": namespace, "name": name},
		"spec":       spec,
	}
}

// toolSetPatchBody wraps metadata and spec fields in a ToolSetPatch envelope.
func toolSetPatchBody(metadata, spec map[string]any) map[string]any {
	body := patchBody(metadata, spec)
	body["kind"] = string(toolsetschema.ToolSetKind)
	return body
}

// decodeToolSet reads a ToolSet response body.
func decodeToolSet(t *testing.T, w *httptest.ResponseRecorder) toolsetschema.ToolSet {
	t.Helper()
	var toolSet toolsetschema.ToolSet
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &toolSet), w.Body.String())
	return toolSet
}

// decodeToolSetList reads a ToolSetList response body.
func decodeToolSetList(t *testing.T, w *httptest.ResponseRecorder) schemaapi.ListToolSetsResponseJson {
	t.Helper()
	var list schemaapi.ListToolSetsResponseJson
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list), w.Body.String())
	return list
}

// generationStates summarizes a generation list as "number:state" pairs.
func generationStates(list schemaapi.ListToolSetsResponseJson) []string {
	result := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		result = append(result, fmt.Sprintf("%d:%s", item.Metadata.Generation, item.Status.Release.State))
	}
	return result
}

// firstTemplateURL returns the URL of a ToolSet's first explicit template.
func firstTemplateURL(toolSet toolsetschema.ToolSet) string {
	return toolSet.Spec.Definition.Source.Explicit.Tools[0].Spec.ProxyHTTP.URL
}

// TestRefreshToolSetSource checks the route's effective grant and the draft
// resource and snapshot returned by a successful refresh.
func TestRefreshToolSetSource(t *testing.T) {
	s, _ := newToolsTestSetup(t)
	ctx := t.Context()
	all := aschema.AllPermissions()
	const namespace = "root.acme"

	// Store an OpenAPI draft with an inline document so no network is needed.
	inline := scommon.RawJSON(`{"openapi":"3.1.0","info":{"title":"Calendar","version":"1.0.0"},"paths":{}}`)
	body := toolSetBody(namespace, "calendar-source", "draft")
	body["spec"].(map[string]any)["definition"] = toolsetschema.ToolSetDefinition{
		Source: toolsetschema.ToolSetSource{
			OpenAPI: &toolsetschema.OpenAPISource{Document: &toolsetschema.OpenAPIDocument{Inline: &inline}},
		},
	}
	w := s.do(t, http.MethodPost, "/toolsets", body, all)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	draft := decodeToolSet(t, w)
	id := apid.ID(draft.Metadata.ID)
	path := "/toolsets/" + id.String() + "/_refreshSource"

	refresh := func(restrictions []aschema.Permission) *httptest.ResponseRecorder {
		t.Helper()
		token, err := s.AuthUtil.GenerateScopedBearerToken(ctx, "refresh-admin", "root", all, restrictions)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		s.Gin.ServeHTTP(response, req)
		return response
	}

	// Restricted JWTs can't refresh unless they allow update on this ToolSet.
	for _, permissions := range [][]aschema.Permission{
		aschema.PermissionsSingleWithResourceIds(namespace, "toolsets", "get", id.String()),
		aschema.PermissionsSingleWithResourceIds("root.other", "toolsets", "update", id.String()),
		aschema.PermissionsSingleWithResourceIds(namespace, "toolsets", "update", apid.New(apid.PrefixToolSet).String()),
	} {
		w = refresh(permissions)
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	}
	_, err := s.Db.GetToolSetOpenAPISnapshot(ctx, id, draft.Metadata.Generation)
	require.ErrorIs(t, err, database.ErrNotFound)

	// An update-only JWT can refresh and receives the same editable generation.
	w = refresh(aschema.PermissionsSingleWithResourceIds(namespace, "toolsets", "update", id.String()))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	refreshed := decodeToolSet(t, w)
	require.Equal(t, draft.Metadata.ID, refreshed.Metadata.ID)
	require.Equal(t, draft.Metadata.Generation, refreshed.Metadata.Generation)
	require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, refreshed.Status.Release.State)
	snapshot, err := s.Db.GetToolSetOpenAPISnapshot(ctx, id, refreshed.Metadata.Generation)
	require.NoError(t, err)
	require.NotContains(t, w.Body.String(), snapshot.Digest)
}

// TestRefreshToolSetSourceErrors exercises public fetch, size, authorization,
// and lifecycle errors and verifies how a diagnostic appears and clears on
// management reads.
func TestRefreshToolSetSourceErrors(t *testing.T) {
	s, connections := newToolsTestSetup(t)
	ctx := t.Context()
	all := aschema.AllPermissions()
	const namespace = "root.acme"
	const privateQuery = "private-query-value"
	const privateBody = "private-response-body"

	// Serve a recoverable upstream failure and a response that exceeds the source byte limit.
	var sends atomic.Int32
	var recovered atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sends.Add(1)
		if req.URL.Path == "/too-large" {
			w.Header().Set("Content-Length", fmt.Sprint(32<<20))
			w.WriteHeader(http.StatusOK)
			return
		}
		if recovered.Load() {
			_, _ = w.Write([]byte(`{"openapi":"3.1.0","info":{"title":"Calendar","version":"1.0.0"},"paths":{}}`))
			return
		}
		http.Error(w, privateBody, http.StatusNotFound)
	}))
	t.Cleanup(upstream.Close)

	create := func(name, path string, fetchRef *meta.ObjectReference) string {
		t.Helper()
		sourceURL := upstream.URL + path + "?key=" + privateQuery
		body := toolSetBody(namespace, name, "draft")
		body["spec"].(map[string]any)["definition"] = toolsetschema.ToolSetDefinition{
			Source: toolsetschema.ToolSetSource{OpenAPI: &toolsetschema.OpenAPISource{
				Document: &toolsetschema.OpenAPIDocument{URL: &sourceURL, FetchConnectionRef: fetchRef},
			}},
		}
		response := s.do(t, http.MethodPost, "/toolsets", body, all)
		require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
		return decodeToolSet(t, response).Metadata.ID
	}
	refresh := func(id string, permissions []aschema.Permission) *httptest.ResponseRecorder {
		t.Helper()
		token, err := s.AuthUtil.GenerateScopedBearerToken(ctx, "refresh-error-admin", "root", all, permissions)
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/toolsets/"+id+"/_refreshSource", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		s.Gin.ServeHTTP(response, req)
		return response
	}
	update := func(id string) []aschema.Permission {
		return aschema.PermissionsSingleWithResourceIds(namespace, "toolsets", "update", id)
	}
	publicError := func(response *httptest.ResponseRecorder, status int) string {
		t.Helper()
		require.Equal(t, status, response.Code, response.Body.String())
		require.NotContains(t, response.Body.String(), upstream.URL)
		require.NotContains(t, response.Body.String(), privateQuery)
		require.NotContains(t, response.Body.String(), privateBody)
		var body httperr.ErrorResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
		return body.Error
	}

	// The caller can tell a provider error from a document size limit.
	fetchFailureID := create("upstream-failure", "/missing", nil)
	require.Contains(t, publicError(refresh(fetchFailureID, update(fetchFailureID)), http.StatusBadGateway), "OpenAPI document fetch returned HTTP 404")

	// Read the failure from the same draft through both management views and
	// the generation list. Only the diagnostic is redacted, since the draft
	// also contains its authored source URL.
	fetchPath := "/toolsets/" + fetchFailureID
	get := aschema.PermissionsSingleWithResourceIds(namespace, "toolsets", "get", fetchFailureID)
	list := aschema.PermissionsSingleWithResourceIds(namespace, "toolsets", "list/generations", fetchFailureID)
	response := s.do(t, http.MethodGet, fetchPath+"/generations/1", nil, list)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	report := decodeToolSet(t, response).Status.ImportDiagnostics
	require.Len(t, report, 1)
	require.Equal(t, toolsetschema.SourceDiagnosticSeverityError, report[0].Severity)
	require.Equal(t, "source-fetch-failed", report[0].Code)
	encoded, err := json.Marshal(report)
	require.NoError(t, err)
	for _, private := range []string{upstream.URL, privateQuery, privateBody} {
		require.NotContains(t, string(encoded), private)
	}
	response = s.do(t, http.MethodGet, fetchPath, nil, get)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, report, decodeToolSet(t, response).Status.ImportDiagnostics)
	response = s.do(t, http.MethodGet, fetchPath+"/generations", nil, list)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	generations := decodeToolSetList(t, response)
	require.Len(t, generations.Items, 1)
	require.Equal(t, report, generations.Items[0].Status.ImportDiagnostics)

	oversizedID := create("oversized-source", "/too-large", nil)
	require.Contains(t, publicError(refresh(oversizedID, update(oversizedID)), http.StatusBadRequest), "document exceeds acquisition byte limit")
	require.EqualValues(t, 2, sends.Load())

	// An absent source and a source the JWT cannot proxy disclose the same error.
	missingConnectionID := apid.New(apid.PrefixConnection)
	missingConnection := connectionschema.NewConnectionReference(missingConnectionID)
	missingSourceID := create("missing-source-connection", "/missing", &missingConnection)
	missingProxy := aschema.PermissionsSingleWithResourceIds(namespace, "connections", "proxy", missingConnectionID.String())
	missingSource := publicError(refresh(missingSourceID, append(update(missingSourceID), missingProxy...)), http.StatusNotFound)
	connection := connections["calendar"]
	require.NoError(t, s.Db.SetConnectionState(ctx, connection.Id, database.ConnectionStateDisconnected))
	disconnectedRef := connectionschema.NewConnectionReference(connection.Id)
	disconnectedID := create("disconnected-source-connection", "/missing", &disconnectedRef)
	deniedSource := publicError(refresh(disconnectedID, update(disconnectedID)), http.StatusNotFound)
	require.Equal(t, "source fetch connection not found or not accessible", missingSource)
	require.Equal(t, missingSource, deniedSource)
	// A denied acquisition leaves no diagnostic for another reader to observe.
	response = s.do(t, http.MethodGet, "/toolsets/"+disconnectedID+"/generations/1", nil, all)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Empty(t, decodeToolSet(t, response).Status.ImportDiagnostics)

	// A proxy grant allows the caller to learn that the connection needs attention.
	proxy := aschema.PermissionsSingleWithResourceIds(connection.Namespace, "connections", "proxy", connection.Id.String())
	allowed := refresh(disconnectedID, append(update(disconnectedID), proxy...))
	require.Contains(t, publicError(allowed, http.StatusConflict), "connection is unavailable")
	require.EqualValues(t, 2, sends.Load(), "unavailable sources never send requests")

	// A request for an absent ToolSet still identifies the missing ToolSet.
	missingToolSet := apid.New(apid.PrefixToolSet).String()
	require.Equal(t, fmt.Sprintf("toolset '%s' not found", missingToolSet), publicError(refresh(missingToolSet, all), http.StatusNotFound))

	// Once the source recovers, the same draft omits the cleared report.
	recovered.Store(true)
	response = refresh(fetchFailureID, update(fetchFailureID))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, uint64(1), decodeToolSet(t, response).Metadata.Generation)
	require.NotContains(t, response.Body.String(), `"importDiagnostics"`)
	response = s.do(t, http.MethodGet, fetchPath+"/generations/1", nil, list)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NotContains(t, response.Body.String(), `"importDiagnostics"`)
}

// TestWriteToolSetSourceRefreshError checks the errors that would otherwise
// require waiting for the source deadline or failing an internal dependency.
func TestWriteToolSetSourceRefreshError(t *testing.T) {
	const privateDetail = "private source client diagnostics"
	for _, tc := range []struct {
		name   string
		err    error
		status int
		body   string
	}{
		{
			name:   "deadline",
			err:    fmt.Errorf("%s: %w", privateDetail, context.DeadlineExceeded),
			status: http.StatusGatewayTimeout,
			body:   `{"error":"OpenAPI source refresh timed out"}`,
		},
		{
			name:   "private infrastructure failure",
			err:    errors.New(privateDetail),
			status: http.StatusInternalServerError,
			body:   `{"error":"Internal Server Error"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			gctx, _ := gin.CreateTestContext(response)
			gctx.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/toolsets/example/_refreshSource", nil)
			writeToolSetSourceRefreshError(gctx, &auth.ResourcePermissionValidator{}, tc.err, apid.New(apid.PrefixToolSet))

			// The error response contains only the public message.
			require.Equal(t, tc.status, response.Code)
			require.JSONEq(t, tc.body, response.Body.String())
		})
	}
}

func TestToolSets(t *testing.T) {
	all := aschema.AllPermissions()

	t.Run("create stores a draft unless primary is requested", func(t *testing.T) {
		s, _ := newToolsTestSetup(t)

		w := s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "drafted", ""), all)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		draft := decodeToolSet(t, w)
		require.Equal(t, uint64(1), draft.Metadata.Generation)
		require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, draft.Spec.Release.DesiredState)
		require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, draft.Status.Release.State)
		require.Equal(t, "root.acme.**", draft.Spec.ConnectionSelector.Namespace, "selector scope defaults to the owner subtree")
		require.Equal(t, draft.Metadata.ID, draft.Metadata.Labels["apxy/tls/-/id"])

		w = s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "published", "primary"), all)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		published := decodeToolSet(t, w)
		require.Equal(t, toolsetschema.ToolSetReleaseStatePrimary, published.Status.Release.State)

		got := s.do(t, http.MethodGet, "/toolsets/"+published.Metadata.ID, nil, all)
		require.Equal(t, http.StatusOK, got.Code, got.Body.String())
		require.Equal(t, "https://{{cfg.apiHost}}/v1/calendars", firstTemplateURL(decodeToolSet(t, got)))
	})

	t.Run("create rejects invalid or unsupported definitions before storing", func(t *testing.T) {
		s, _ := newToolsTestSetup(t)

		badTemplate := toolSetBody("root.acme", "bad-template", "")
		badTemplate["spec"].(map[string]any)["definition"] = toolSetDefinition(toolSetTemplate("bad", "https://{{#cfg.apiHost}}/v1"))
		w := s.do(t, http.MethodPost, "/toolsets", badTemplate, all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "explicit.tools[0].spec.proxyHttp")

		javascript := toolSetBody("root.acme", "js", "")
		template := toolSetTemplate("js", "")
		spec := template["spec"].(map[string]any)
		delete(spec, "proxyHttp")
		spec["javascript"] = "function execute(params, context) { return {}; }"
		javascript["spec"].(map[string]any)["definition"] = toolSetDefinition(template)
		w = s.do(t, http.MethodPost, "/toolsets", javascript, all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "explicit.tools[0].spec.javascript")

		mcp := toolSetBody("root.acme", "mcp", "")
		mcp["spec"].(map[string]any)["definition"] = map[string]any{
			"source": map[string]any{"mcp": map[string]any{"endpoint": "https://example.com/mcp", "transport": "streamableHttp"}},
		}
		w = s.do(t, http.MethodPost, "/toolsets", mcp, all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "not supported yet")

		ancestor := toolSetBody("root.acme", "ancestor", "")
		ancestor["spec"].(map[string]any)["connectionSelector"] = map[string]any{"namespace": "root.**", "matchLabels": map[string]string{}}
		w = s.do(t, http.MethodPost, "/toolsets", ancestor, all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())

		missingNamespace := s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.missing", "orphan", ""), all)
		require.Equal(t, http.StatusBadRequest, missingNamespace.Code, missingNamespace.Body.String())

		withStatus := toolSetBody("root.acme", "status", "")
		withStatus["status"] = map[string]any{"release": map[string]any{"state": "primary"}}
		w = s.do(t, http.MethodPost, "/toolsets", withStatus, all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())

		list := s.do(t, http.MethodGet, "/toolsets", nil, all)
		require.Equal(t, http.StatusOK, list.Code, list.Body.String())
		require.Empty(t, decodeToolSetList(t, list).Items, "rejected definitions are never stored")
	})

	t.Run("create enforces names and permissions", func(t *testing.T) {
		s, _ := newToolsTestSetup(t)
		require.Equal(t, http.StatusCreated, s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "dupe", ""), all).Code)

		w := s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "dupe", ""), all)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())

		w = s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "wrong-ns", ""),
			aschema.PermissionsSingle("root.other.**", "toolsets", "create"))
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())

		w = s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "tools-grant", ""),
			aschema.PermissionsSingle("root.**", "tools", "create"))
		require.Equal(t, http.StatusForbidden, w.Code, "tool grants do not authorize toolset management")

		w = s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "granted", ""),
			aschema.PermissionsSingle("root.acme.**", "toolsets", "create"))
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		id := decodeToolSet(t, w).Metadata.ID

		w = s.do(t, http.MethodGet, "/toolsets/"+id, nil, aschema.PermissionsSingle("root.other.**", "toolsets", "get"))
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		w = s.do(t, http.MethodGet, "/toolsets/"+id+"/generations", nil, aschema.PermissionsSingle("root.**", "toolsets", "get"))
		require.Equal(t, http.StatusForbidden, w.Code, "generation reads require list/generations")
		w = s.do(t, http.MethodGet, "/toolsets/"+id+"/generations", nil, aschema.PermissionsSingle("root.**", "toolsets", "list/generations"))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})

	t.Run("logical metadata and selector updates never create generations", func(t *testing.T) {
		s, _ := newToolsTestSetup(t)
		created := decodeToolSet(t, s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "calendar", "primary"), all))
		path := "/toolsets/" + created.Metadata.ID

		w := s.do(t, http.MethodPatch, path, toolSetPatchBody(
			map[string]any{"name": "scheduling", "labels": map[string]string{"tier": "gold"}},
			map[string]any{"connectionSelector": map[string]any{"matchLabels": map[string]string{"provider": "google"}}},
		), all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		updated := decodeToolSet(t, w)
		require.Equal(t, "scheduling", string(updated.Metadata.Name))
		require.Equal(t, "gold", updated.Metadata.Labels["tier"])
		require.Equal(t, "scheduling", updated.Metadata.Labels["apxy/tls/-/name"])
		require.Equal(t, map[string]string{"provider": "google"}, updated.Spec.ConnectionSelector.MatchLabels)
		require.Equal(t, "root.acme.**", updated.Spec.ConnectionSelector.Namespace)
		require.Equal(t, uint64(1), updated.Metadata.Generation)
		require.Equal(t, toolsetschema.ToolSetReleaseStatePrimary, updated.Status.Release.State)

		generations := decodeToolSetList(t, s.do(t, http.MethodGet, path+"/generations", nil, all))
		require.Equal(t, []string{"1:primary"}, generationStates(generations))

		w = s.do(t, http.MethodPatch, path, toolSetPatchBody(nil, map[string]any{
			"connectionSelector": map[string]any{"namespace": "root.**", "matchLabels": map[string]string{}},
		}), all)
		require.Equal(t, http.StatusBadRequest, w.Code, "selectors cannot reach outside the owner subtree")

		w = s.do(t, http.MethodPatch, path, toolSetPatchBody(map[string]any{"generation": 1}, nil), all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	})

	t.Run("definition changes go through a draft and publication", func(t *testing.T) {
		s, _ := newToolsTestSetup(t)
		created := decodeToolSet(t, s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "calendar", "primary"), all))
		path := "/toolsets/" + created.Metadata.ID
		changed := toolSetDefinition(toolSetTemplate("list-calendars", "https://{{cfg.apiHost}}/v2/calendars"))

		// A definition change at the logical endpoint creates a draft; the primary
		// that new connections install is untouched.
		w := s.do(t, http.MethodPatch, path, toolSetPatchBody(nil, map[string]any{"definition": changed}), all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		draft := decodeToolSet(t, w)
		require.Equal(t, uint64(2), draft.Metadata.Generation)
		require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, draft.Status.Release.State)

		current := decodeToolSet(t, s.do(t, http.MethodGet, path, nil, all))
		require.Equal(t, uint64(1), current.Metadata.Generation)
		require.Equal(t, "https://{{cfg.apiHost}}/v1/calendars", firstTemplateURL(current))

		// A second definition change edits the same draft.
		again := toolSetDefinition(toolSetTemplate("list-calendars", "https://{{cfg.apiHost}}/v3/calendars"))
		w = s.do(t, http.MethodPatch, path, toolSetPatchBody(nil, map[string]any{"definition": again}), all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, uint64(2), decodeToolSet(t, w).Metadata.Generation)

		// An invalid edit is rejected and leaves the draft as it was.
		invalid := toolSetDefinition(toolSetTemplate("list-calendars", "https://{{#cfg.apiHost}}"))
		w = s.do(t, http.MethodPatch, path, toolSetPatchBody(nil, map[string]any{"definition": invalid}), all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		stored := decodeToolSet(t, s.do(t, http.MethodGet, path+"/generations/2", nil, all))
		require.Equal(t, "https://{{cfg.apiHost}}/v3/calendars", firstTemplateURL(stored))

		// At the logical endpoint, primary intent alone is already satisfied by the
		// existing primary, so it neither publishes the pending draft nor adds one.
		w = s.do(t, http.MethodPatch, path, toolSetPatchBody(nil, map[string]any{"release": map[string]any{"desiredState": "primary"}}), all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, uint64(1), decodeToolSet(t, w).Metadata.Generation)

		// Publishing the draft promotes it and demotes the previous primary.
		w = s.do(t, http.MethodPatch, path+"/generations/2", toolSetPatchBody(nil, map[string]any{"release": map[string]any{"desiredState": "primary"}}), all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		published := decodeToolSet(t, w)
		require.Equal(t, uint64(2), published.Metadata.Generation)
		require.Equal(t, toolsetschema.ToolSetReleaseStatePrimary, published.Status.Release.State)

		// The generation list is oldest first by default.
		generations := decodeToolSetList(t, s.do(t, http.MethodGet, path+"/generations", nil, all))
		require.Equal(t, []string{"1:active", "2:primary"}, generationStates(generations))
		for _, item := range generations.Items {
			require.Equal(t, toolsetschema.ToolSetReleaseStatePrimary, item.Spec.Release.DesiredState, "published generations keep primary intent")
		}

		// A definition with primary intent at the logical endpoint drafts and
		// publishes in one request.
		w = s.do(t, http.MethodPatch, path, toolSetPatchBody(nil, map[string]any{
			"definition": changed,
			"release":    map[string]any{"desiredState": "primary"},
		}), all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, uint64(3), decodeToolSet(t, w).Metadata.Generation)
		generations = decodeToolSetList(t, s.do(t, http.MethodGet, path+"/generations", nil, all))
		require.Equal(t, []string{"1:active", "2:active", "3:primary"}, generationStates(generations))
	})

	t.Run("generation endpoints edit drafts only and project the current selector", func(t *testing.T) {
		s, _ := newToolsTestSetup(t)
		created := decodeToolSet(t, s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "calendar", "primary"), all))
		path := "/toolsets/" + created.Metadata.ID

		// An empty body clones the newest generation into a draft.
		w := s.do(t, http.MethodPost, path+"/generations", nil, all)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		draft := decodeToolSet(t, w)
		require.Equal(t, uint64(2), draft.Metadata.Generation)
		require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, draft.Spec.Release.DesiredState)
		require.Equal(t, firstTemplateURL(created), firstTemplateURL(draft))

		w = s.do(t, http.MethodPost, path+"/generations", nil, all)
		require.Equal(t, http.StatusConflict, w.Code, "only one draft may exist")

		// Logical fields cannot be written through a generation.
		w = s.do(t, http.MethodPatch, path+"/generations/2", toolSetPatchBody(nil, map[string]any{
			"connectionSelector": map[string]any{"matchLabels": map[string]string{"provider": "google"}},
		}), all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		w = s.do(t, http.MethodPatch, path+"/generations/2", toolSetPatchBody(map[string]any{"name": "renamed"}, nil), all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())

		// Published definitions are immutable, but an empty patch is a no-op.
		changed := toolSetDefinition(toolSetTemplate("list-calendars", "https://{{cfg.apiHost}}/v2/calendars"))
		w = s.do(t, http.MethodPatch, path+"/generations/1", toolSetPatchBody(nil, map[string]any{"definition": changed}), all)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		w = s.do(t, http.MethodPatch, path+"/generations/1", toolSetPatchBody(nil, nil), all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		// Edit and publish the draft in one request.
		w = s.do(t, http.MethodPatch, path+"/generations/2", toolSetPatchBody(nil, map[string]any{
			"definition": changed,
			"release":    map[string]any{"desiredState": "primary"},
		}), all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, toolsetschema.ToolSetReleaseStatePrimary, decodeToolSet(t, w).Status.Release.State)

		// A later selector change is projected onto every generation.
		w = s.do(t, http.MethodPatch, path, toolSetPatchBody(nil, map[string]any{
			"connectionSelector": map[string]any{"matchLabels": map[string]string{"provider": "google"}},
		}), all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		old := decodeToolSet(t, s.do(t, http.MethodGet, path+"/generations/1", nil, all))
		require.Equal(t, toolsetschema.ToolSetReleaseStateActive, old.Status.Release.State)
		require.Equal(t, map[string]string{"provider": "google"}, old.Spec.ConnectionSelector.MatchLabels)

		// A generation patch can create and publish a new draft directly.
		w = s.do(t, http.MethodPost, path+"/generations", toolSetPatchBody(nil, map[string]any{
			"definition": toolSetDefinition(),
			"release":    map[string]any{"desiredState": "primary"},
		}), all)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		require.Equal(t, uint64(3), decodeToolSet(t, w).Metadata.Generation)
		// The default oldest-first order pages through the cursor to the new primary.
		generations := decodeToolSetList(t, s.do(t, http.MethodGet, path+"/generations?limit=2", nil, all))
		require.Equal(t, []string{"1:active", "2:active"}, generationStates(generations))
		require.NotEmpty(t, generations.Metadata.Continue)
		next := decodeToolSetList(t, s.do(t, http.MethodGet, path+"/generations?continue="+url.QueryEscape(generations.Metadata.Continue), nil, all))
		require.Equal(t, []string{"3:primary"}, generationStates(next))

		w = s.do(t, http.MethodGet, path+"/generations/9", nil, all)
		require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
		w = s.do(t, http.MethodGet, path+"/generations/zero", nil, all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	})

	t.Run("list filters and paginates within the caller's scope", func(t *testing.T) {
		s, _ := newToolsTestSetup(t)
		for _, item := range []struct{ namespace, name string }{
			{"root.acme", "calendar"}, {"root.acme", "crm"}, {"root.acme", "mail"}, {"root.other", "calendar"},
		} {
			w := s.do(t, http.MethodPost, "/toolsets", toolSetBody(item.namespace, item.name, ""), all)
			require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		}

		page := decodeToolSetList(t, s.do(t, http.MethodGet, "/toolsets?namespace=root.acme&limit=2", nil, all))
		require.Len(t, page.Items, 2)
		require.NotEmpty(t, page.Metadata.Continue)
		next := decodeToolSetList(t, s.do(t, http.MethodGet, "/toolsets?continue="+url.QueryEscape(page.Metadata.Continue), nil, all))
		require.Len(t, next.Items, 1)
		require.Empty(t, next.Metadata.Continue)

		named := decodeToolSetList(t, s.do(t, http.MethodGet, "/toolsets?name=calendar", nil, all))
		require.Len(t, named.Items, 2)

		scoped := decodeToolSetList(t, s.do(t, http.MethodGet, "/toolsets", nil, aschema.PermissionsSingle("root.other.**", "toolsets", "list")))
		require.Len(t, scoped.Items, 1)
		require.Equal(t, "root.other", scoped.Items[0].Metadata.Namespace)

		w := s.do(t, http.MethodGet, "/toolsets?limit=0", nil, all)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	})

	t.Run("lists order results and reject invalid ordering", func(t *testing.T) {
		s, _ := newToolsTestSetup(t)

		// Create ToolSets out of alphabetical order.
		var path string
		for _, name := range []string{"bravo", "alpha", "charlie"} {
			w := s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", name, "primary"), all)
			require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
			path = "/toolsets/" + decodeToolSet(t, w).Metadata.ID
		}

		// Give the last ToolSet a second generation for the generation list.
		require.Equal(t, http.StatusCreated, s.do(t, http.MethodPost, path+"/generations", nil, all).Code)

		names := func(listPath string) []string {
			w := s.do(t, http.MethodGet, listPath, nil, all)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			list := decodeToolSetList(t, w)
			result := make([]string, 0, len(list.Items))
			for _, item := range list.Items {
				result = append(result, string(item.Metadata.Name))
			}
			return result
		}

		// The logical list sorts by name in both directions.
		require.Equal(t, []string{"alpha", "bravo", "charlie"}, names("/toolsets?orderBy=name"))
		require.Equal(t, []string{"charlie", "bravo", "alpha"}, names("/toolsets?orderBy="+url.QueryEscape("name desc")))

		// A cursor keeps the requested order on the next page.
		page := decodeToolSetList(t, s.do(t, http.MethodGet, "/toolsets?limit=2&orderBy="+url.QueryEscape("name desc"), nil, all))
		require.NotEmpty(t, page.Metadata.Continue)
		require.Equal(t, []string{"alpha"}, names("/toolsets?continue="+url.QueryEscape(page.Metadata.Continue)))

		// Generations default to oldest first, and orderBy overrides that.
		generations := decodeToolSetList(t, s.do(t, http.MethodGet, path+"/generations", nil, all))
		require.Equal(t, []string{"1:primary", "2:draft"}, generationStates(generations))
		generations = decodeToolSetList(t, s.do(t, http.MethodGet, path+"/generations?orderBy="+url.QueryEscape("generation desc"), nil, all))
		require.Equal(t, []string{"2:draft", "1:primary"}, generationStates(generations))

		// Unknown fields and directions are client errors on both lists.
		require.Equal(t, http.StatusBadRequest, s.do(t, http.MethodGet, "/toolsets?orderBy=bogus", nil, all).Code)
		require.Equal(t, http.StatusBadRequest, s.do(t, http.MethodGet, "/toolsets?orderBy="+url.QueryEscape("name sideways"), nil, all).Code)
		require.Equal(t, http.StatusBadRequest, s.do(t, http.MethodGet, path+"/generations?orderBy=name", nil, all).Code)
	})

	t.Run("write responses match stored timestamps", func(t *testing.T) {
		s, _ := newToolsTestSetup(t)

		// A nanosecond clock exposes sub-microsecond values PostgreSQL cannot store.
		ctx := apctx.WithFixedClock(context.Background(), time.Date(2026, 10, 30, 12, 0, 0, 123456789, time.UTC))

		// The create response carries the same timestamps as a later read.
		var body toolsetschema.ToolSet
		encoded, err := json.Marshal(toolSetBody("root.acme", "precise", "primary"))
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(encoded, &body))
		created, err := s.Core.CreateToolSet(ctx, &body)
		require.NoError(t, err)
		stored, err := s.Core.GetToolSet(ctx, created.GetId())
		require.NoError(t, err)
		require.Equal(t, stored.GetResource().Metadata, created.GetResource().Metadata)

		// A metadata update and a new draft do too.
		patch := toolsetschema.NewToolSetPatch()
		name := scommon.ResourceName("renamed")
		patch.Metadata.Name = &name
		updated, err := s.Core.UpdateToolSet(ctx, created.GetId(), patch)
		require.NoError(t, err)
		stored, err = s.Core.GetToolSet(ctx, created.GetId())
		require.NoError(t, err)
		require.Equal(t, stored.GetResource().Metadata, updated.GetResource().Metadata)

		draft, err := s.Core.CreateToolSetGeneration(ctx, created.GetId(), nil)
		require.NoError(t, err)
		stored, err = s.Core.GetToolSetGeneration(ctx, created.GetId(), draft.GetGeneration())
		require.NoError(t, err)
		require.Equal(t, stored.GetResource().Metadata, draft.GetResource().Metadata)
	})

	t.Run("delete is idempotent and frees the name", func(t *testing.T) {
		s, _ := newToolsTestSetup(t)
		created := decodeToolSet(t, s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "calendar", "primary"), all))
		path := "/toolsets/" + created.Metadata.ID

		w := s.do(t, http.MethodDelete, path, nil, aschema.PermissionsSingle("root.other.**", "toolsets", "delete"))
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())

		require.Equal(t, http.StatusNoContent, s.do(t, http.MethodDelete, path, nil, all).Code)
		require.Equal(t, http.StatusNoContent, s.do(t, http.MethodDelete, path, nil, all).Code)
		require.Equal(t, http.StatusNotFound, s.do(t, http.MethodGet, path, nil, all).Code)
		require.Equal(t, http.StatusNotFound, s.do(t, http.MethodGet, path+"/generations/1", nil, all).Code)

		w = s.do(t, http.MethodPost, "/toolsets", toolSetBody("root.acme", "calendar", ""), all)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	})
}

// TestToolSetJavaScriptPublication compiles JavaScript templates without choosing
// a connection or running initialization, including when promoting an existing draft.
func TestToolSetJavaScriptPublication(t *testing.T) {
	s, _ := newToolsTestSetup(t)
	all := aschema.AllPermissions()
	const source = `const path = connectorPath(); async function execute(params, context) {
		return context.connections[0].fetch(path);
	}`
	template := toolSetTemplate("customer-lookup", "")
	spec := template["spec"].(map[string]any)
	delete(spec, "proxyHttp")
	spec["javascript"] = source
	body := toolSetBody("root.acme", "javascript-templates", "")
	body["spec"].(map[string]any)["definition"] = toolSetDefinition(template)

	// The helper is intentionally unavailable: only per-connection installation can validate it.
	w := s.do(t, http.MethodPost, "/toolsets", body, all)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	created := decodeToolSet(t, w)
	require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, created.Status.Release.State)
	path := "/toolsets/" + created.Metadata.ID + "/generations/1"

	for name, change := range map[string]map[string]any{
		"syntax": {"javascript": `async function execute( {`},
		"entry":  {"javascript": `function execute() { return true; }`},
		"host":   {"javascript": `const fetch = 1; async function execute() {}`},
		"schema": {"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "invalid"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			invalid := toolSetTemplate("customer-lookup", "")
			invalidSpec := invalid["spec"].(map[string]any)
			delete(invalidSpec, "proxyHttp")
			invalidSpec["javascript"] = source
			for field, value := range change {
				invalidSpec[field] = value
			}

			// A failed replacement cannot change the draft's definition or release state.
			w := s.do(t, http.MethodPatch, path, toolSetPatchBody(nil, map[string]any{
				"definition": toolSetDefinition(invalid),
			}), all)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			w = s.do(t, http.MethodGet, path, nil, all)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			stored := decodeToolSet(t, w)
			require.Equal(t, source, *stored.Spec.Definition.Source.Explicit.Tools[0].Spec.Javascript)
			require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, stored.Status.Release.State)
		})
	}

	// Publication rechecks the exact draft source without a sample connector or I/O.
	w = s.do(t, http.MethodPatch, path, toolSetPatchBody(nil, map[string]any{
		"release": map[string]any{"desiredState": "primary"},
	}), all)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	published := decodeToolSet(t, w)
	require.Equal(t, toolsetschema.ToolSetReleaseStatePrimary, published.Status.Release.State)
	require.Equal(t, source, *published.Spec.Definition.Source.Explicit.Tools[0].Spec.Javascript)
}
