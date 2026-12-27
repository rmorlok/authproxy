package core

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/golang/mock/gomock"
	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encrypt"
	"github.com/rmorlok/authproxy/internal/httpf"
	authschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

// newOpenAPISourceRefreshTestService uses real storage and randomized namespace
// encryption so retaining ciphertext on an unchanged refresh is observable.
func newOpenAPISourceRefreshTestService(t *testing.T) (*service, database.DB) {
	t.Helper()
	cfg, db := database.MustApplyBlankTestDbConfig(t, nil)
	_, encryption := encrypt.NewTestEncryptService(cfg, db)
	return &service{db: db, encrypt: encryption, logger: aplog.NewNoopLogger()}, db
}

// openAPISourceRefreshResource supplies a complete OpenAPI draft declaration.
func openAPISourceRefreshResource(document *toolsetschema.OpenAPIDocument) *toolsetschema.ToolSet {
	return &toolsetschema.ToolSet{
		TypeMeta: meta.NewTypeMeta(toolsetschema.ToolSetKind),
		Metadata: meta.ObjectMeta{Namespace: "root", Name: "calendar-tools"},
		Spec: toolsetschema.ToolSetSpec{
			ConnectionSelector: &toolsetschema.ConnectionSelector{MatchLabels: map[string]string{}},
			Release:            toolsetschema.ToolSetReleaseSpec{DesiredState: toolsetschema.ToolSetReleaseStateDraft},
			Definition: toolsetschema.ToolSetDefinition{
				Source: toolsetschema.ToolSetSource{
					OpenAPI: &toolsetschema.OpenAPISource{Document: document},
				},
			},
		},
	}
}

// openAPISourceRefreshOperator grants update on just the addressed ToolSet.
func openAPISourceRefreshOperator(id apid.ID) *authcore.RequestAuth {
	return openAPISourceTestAuth(authschema.PermissionsSingleWithResourceIds("root", "toolsets", "update", id.String()))
}

// TestRefreshToolSetSourceDraftLifecycle covers draft authoring, successful
// and unchanged snapshots, and retention when the upstream document fails.
func TestRefreshToolSetSourceDraftLifecycle(t *testing.T) {
	const sourceURL = "https://documents.example.test/openapi.json?token=private-query"
	const modelURI = "https://documents.example.test/model.json"
	s, db := newOpenAPISourceRefreshTestService(t)
	body := `{"openapi":"3.1.0","info":{"title":"Calendar","version":"1"},"paths":{}}`
	var reportedLength int64 = -1
	var sends int
	var duringFetch func()
	s.httpf = httpf.CreateFactory(nil, nil, openAPISourceTestTransport(func(_ httpf.RequestInfo, req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, sourceURL, req.URL.String())
		_, bounded := req.Context().Deadline()
		require.True(t, bounded)
		sends++
		if duringFetch != nil {
			duringFetch()
		}
		return &http.Response{
			StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), ContentLength: reportedLength,
		}, nil
	}), nil)
	resource := openAPISourceRefreshResource(&toolsetschema.OpenAPIDocument{URL: util.ToPtr(sourceURL)})
	resource.Spec.Definition.Source.OpenAPI.References = &toolsetschema.OpenAPIReferenceConfig{
		Bundle: map[string]common.RawJSON{modelURI: common.RawJSON(`{"maximum":9007199254740993}`)},
	}

	// Authoring a valid draft stores the definition before any source GET.
	created, err := s.CreateToolSet(t.Context(), resource)
	require.NoError(t, err)
	id, generation := created.GetId(), created.GetGeneration()
	require.Zero(t, sends)
	_, err = db.GetToolSetOpenAPISnapshot(t.Context(), id, generation)
	require.ErrorIs(t, err, database.ErrNotFound)
	ra := openAPISourceRefreshOperator(id)
	ctx := ra.ContextWith(t.Context())

	// The first explicit refresh captures the declared URI and bundled data.
	refreshed, err := s.RefreshToolSetSource(ctx, ra, id)
	require.NoError(t, err)
	require.Equal(t, generation, refreshed.GetGeneration())
	require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, refreshed.GetState())
	first, err := db.GetToolSetOpenAPISnapshot(ctx, id, generation)
	require.NoError(t, err)
	loaded, err := s.decryptOpenAPISourceSnapshot(ctx, first.EncryptedSnapshot, first.Digest, 8192)
	require.NoError(t, err)
	require.Equal(t, sourceURL, loaded.DocumentURI)
	require.Equal(t, common.RawJSON(`{"maximum":9007199254740993}`), loaded.References[modelURI])
	require.Equal(t, 1, sends)

	// Property order and whitespace differences produce the same artifact.
	body = `{"paths": {}, "info": {"version":"1", "title":"Calendar"}, "openapi": "3.1.0"}`
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.NoError(t, err)
	same, err := db.GetToolSetOpenAPISnapshot(ctx, id, generation)
	require.NoError(t, err)
	require.Equal(t, first, same)

	// Changed content commits at a new draft revision.
	body = `{"openapi":"3.1.0","info":{"title":"Calendar","version":"2"},"paths":{}}`
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.NoError(t, err)
	last, err := db.GetToolSetOpenAPISnapshot(ctx, id, generation)
	require.NoError(t, err)
	require.NotEqual(t, first.Digest, last.Digest)
	require.Equal(t, first.GenerationRevision+1, last.GenerationRevision)

	// Invalid provider content produces a safe diagnostic and retains the
	// previous snapshot and its revision.
	body = `{"openapi": "3.1.0", "private-upstream-body":`
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private-")
	failed, err := s.GetToolSetGeneration(ctx, id, generation)
	require.NoError(t, err)
	findings := failed.GetResource().Status.ImportDiagnostics
	require.Len(t, findings, 1)
	require.Equal(t, "invalid-document", findings[0].Code)
	require.Equal(t, toolsetschema.SourceDiagnosticSeverityError, findings[0].Severity)
	require.NotContains(t, findings[0].Message, "private-")
	retained, err := db.GetToolSetOpenAPISnapshot(ctx, id, generation)
	require.NoError(t, err)
	require.Equal(t, last, retained)
	require.Equal(t, 4, sends)

	// A later failure replaces the report with the document size finding.
	body = `{"openapi":"3.1.0","info":{"title":"Calendar","version":"3"},"paths":{}}`
	reportedLength = openAPISourceDocumentBytes + 1
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.ErrorContains(t, err, "acquisition byte limit")
	failed, err = s.GetToolSetGeneration(ctx, id, generation)
	require.NoError(t, err)
	findings = failed.GetResource().Status.ImportDiagnostics
	require.Len(t, findings, 1)
	require.Equal(t, "invalid-source", findings[0].Code)
	retained, err = db.GetToolSetOpenAPISnapshot(ctx, id, generation)
	require.NoError(t, err)
	require.Equal(t, last, retained)

	// Editing the draft during acquisition fences the prepared snapshot.
	reportedLength = -1
	duringFetch = func() {
		updated, err := s.UpdateToolSetGeneration(ctx, id, generation, releasePatch(toolsetschema.ToolSetReleaseStateDraft, &resource.Spec.Definition))
		require.NoError(t, err)
		require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, updated.GetState())
	}
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.ErrorIs(t, err, ErrToolSetConflict)
	retained, err = db.GetToolSetOpenAPISnapshot(ctx, id, generation)
	require.NoError(t, err)
	require.Equal(t, last, retained)

	// Publication requires an operation compiler and performs no source GET.
	_, err = s.UpdateToolSetGeneration(ctx, id, generation, releasePatch(toolsetschema.ToolSetReleaseStatePrimary, nil))
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.Equal(t, 6, sends)
}

// TestRefreshToolSetSourceFencesOutcomes checks that an unchanged success wins
// over a stale report, while cancellation and private errors leave it intact.
func TestRefreshToolSetSourceFencesOutcomes(t *testing.T) {
	s, db := newOpenAPISourceRefreshTestService(t)
	const sourceURL = "https://documents.example.test/openapi.json"
	const document = `{"openapi":"3.1.0","info":{"title":"Calendar","version":"1"},"paths":{}}`
	var duringFetch func()
	s.httpf = httpf.CreateFactory(nil, nil, openAPISourceTestTransport(func(_ httpf.RequestInfo, _ *http.Request) (*http.Response, error) {
		body := document
		if duringFetch != nil {
			duringFetch()
			body = `{"openapi":`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}), nil)

	// Establish a valid snapshot and capture the generation's two revisions.
	created, err := s.CreateToolSet(t.Context(), openAPISourceRefreshResource(&toolsetschema.OpenAPIDocument{URL: util.ToPtr(sourceURL)}))
	require.NoError(t, err)
	id, generation := created.GetId(), created.GetGeneration()
	ra := openAPISourceRefreshOperator(id)
	ctx := ra.ContextWith(t.Context())
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.NoError(t, err)
	before, err := db.GetToolSetGeneration(ctx, id, generation)
	require.NoError(t, err)

	// Complete an identical refresh during the first fetch. The later failure
	// captured the now-stale refresh revision and cannot replace the outcome.
	duringFetch = func() {
		duringFetch = nil
		_, err := s.RefreshToolSetSource(ctx, ra, id)
		require.NoError(t, err)
	}
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.ErrorIs(t, err, ErrToolSetConflict)
	winner, err := db.GetToolSetGeneration(ctx, id, generation)
	require.NoError(t, err)
	require.Equal(t, before.Revision, winner.Revision)
	require.Equal(t, before.OpenAPIRefreshRevision+1, winner.OpenAPIRefreshRevision)
	require.Empty(t, winner.ImportDiagnostics)

	// Cancel during an authorized fetch, then simulate a private preparation
	// failure. Neither attempt may advance the revision or add diagnostics.
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	duringFetch = cancel
	_, err = s.RefreshToolSetSource(canceled, ra, id)
	require.ErrorIs(t, err, context.Canceled)
	s.httpf = nil
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.ErrorContains(t, err, "prepare direct OpenAPI source client")
	after, err := db.GetToolSetGeneration(ctx, id, generation)
	require.NoError(t, err)
	require.Equal(t, winner.OpenAPIRefreshRevision, after.OpenAPIRefreshRevision)
	require.Empty(t, after.ImportDiagnostics)
}

// TestRefreshToolSetSourceClonesNewestPublished seeds published definitions
// through storage and ensures refresh selects the newest one for its draft.
func TestRefreshToolSetSourceClonesNewestPublished(t *testing.T) {
	s, db := newOpenAPISourceRefreshTestService(t)
	ctx := t.Context()
	const olderDocument = `{"openapi":"3.1.0","info":{"title":"Older","version":"1"},"paths":{}}`
	const newestDocument = `{"openapi":"3.1.0","info":{"title":"Newest","version":"2"},"paths":{}}`
	firstResource := openAPISourceRefreshResource(&toolsetschema.OpenAPIDocument{Inline: util.ToPtr(common.RawJSON(olderDocument))})
	first, err := s.CreateToolSet(ctx, firstResource)
	require.NoError(t, err)
	id := first.GetId()

	// Only storage publishes the fixtures. The core does not publish OpenAPI.
	_, err = db.PublishToolSetGeneration(ctx, id, first.GetGeneration(), 1)
	require.NoError(t, err)
	secondResource := openAPISourceRefreshResource(&toolsetschema.OpenAPIDocument{Inline: util.ToPtr(common.RawJSON(newestDocument))})
	second, err := s.CreateToolSetGeneration(ctx, id, releasePatch(toolsetschema.ToolSetReleaseStateDraft, &secondResource.Spec.Definition))
	require.NoError(t, err)
	published, err := db.PublishToolSetGeneration(ctx, id, second.GetGeneration(), 1)
	require.NoError(t, err)

	// The newest definition, rather than the oldest generation, supplies
	// both the cloned definition and the captured content.
	ra := openAPISourceRefreshOperator(id)
	refreshed, err := s.RefreshToolSetSource(ra.ContextWith(ctx), ra, id)
	require.NoError(t, err)
	require.Equal(t, second.GetGeneration()+1, refreshed.GetGeneration())
	require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, refreshed.GetState())
	require.JSONEq(t, newestDocument, string(*refreshed.GetResource().Spec.Definition.Source.OpenAPI.Document.Inline))
	stored, err := db.GetToolSetOpenAPISnapshot(ctx, id, refreshed.GetGeneration())
	require.NoError(t, err)
	loaded, err := s.decryptOpenAPISourceSnapshot(ctx, stored.EncryptedSnapshot, stored.Digest, 8192)
	require.NoError(t, err)
	require.JSONEq(t, newestDocument, string(loaded.Document))

	// Refresh preserves the active publication and its revision.
	primary, err := db.GetToolSetGenerationByState(ctx, id, toolsetschema.ToolSetReleaseStatePrimary)
	require.NoError(t, err)
	require.Equal(t, published.Generation, primary.Generation)
	require.Equal(t, published.Revision, primary.Revision)
	_, err = db.GetToolSetOpenAPISnapshot(ctx, id, published.Generation)
	require.ErrorIs(t, err, database.ErrNotFound)
}

// TestRefreshToolSetSourceFailedClone reports a failed refresh in a new draft
// and preserves the definition and snapshot on the published generation.
func TestRefreshToolSetSourceFailedClone(t *testing.T) {
	s, db := newOpenAPISourceRefreshTestService(t)
	const sourceURL = "https://documents.example.test/openapi.json?key=private-query"
	upstreamStatus := http.StatusOK
	s.httpf = httpf.CreateFactory(nil, nil, openAPISourceTestTransport(func(_ httpf.RequestInfo, _ *http.Request) (*http.Response, error) {
		body := `{"openapi":"3.1.0","info":{"title":"Calendar","version":"1"},"paths":{}}`
		if upstreamStatus != http.StatusOK {
			body = "private-provider-error"
		}
		return &http.Response{StatusCode: upstreamStatus, Body: io.NopCloser(strings.NewReader(body))}, nil
	}), nil)

	// Capture and publish a valid source through storage so no editable draft
	// exists when the provider's response changes.
	created, err := s.CreateToolSet(t.Context(), openAPISourceRefreshResource(&toolsetschema.OpenAPIDocument{URL: util.ToPtr(sourceURL)}))
	require.NoError(t, err)
	id, generation := created.GetId(), created.GetGeneration()
	ra := openAPISourceRefreshOperator(id)
	ctx := ra.ContextWith(t.Context())
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.NoError(t, err)
	snapshot, err := db.GetToolSetOpenAPISnapshot(ctx, id, generation)
	require.NoError(t, err)
	published, err := db.PublishToolSetGeneration(ctx, id, generation, snapshot.GenerationRevision)
	require.NoError(t, err)

	// The failed action clones the released definition and records only a
	// redacted diagnostic in the new generation's status.
	upstreamStatus = http.StatusBadGateway
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.ErrorContains(t, err, "502")
	draft, err := s.GetToolSetGeneration(ctx, id, generation+1)
	require.NoError(t, err)
	require.Equal(t, toolsetschema.ToolSetReleaseStateDraft, draft.GetState())
	resource := draft.GetResource()
	require.Equal(t, sourceURL, *resource.Spec.Definition.Source.OpenAPI.Document.URL)
	require.Len(t, resource.Status.ImportDiagnostics, 1)
	diagnostic := resource.Status.ImportDiagnostics[0]
	require.Equal(t, "source-fetch-failed", diagnostic.Code)
	require.Equal(t, toolsetschema.SourceDiagnosticSeverityError, diagnostic.Severity)
	require.NotContains(t, diagnostic.Message, "private-")
	resource.Status.ImportDiagnostics[0].Message = "mutated response"
	require.Equal(t, diagnostic, draft.GetResource().Status.ImportDiagnostics[0])
	_, err = db.GetToolSetOpenAPISnapshot(ctx, id, draft.GetGeneration())
	require.ErrorIs(t, err, database.ErrNotFound)

	// The primary still serves its original data, with no failed report.
	primary, err := db.GetToolSetGenerationByState(ctx, id, toolsetschema.ToolSetReleaseStatePrimary)
	require.NoError(t, err)
	require.Equal(t, published.Generation, primary.Generation)
	require.Equal(t, published.Revision, primary.Revision)
	require.Equal(t, published.OpenAPIRefreshRevision, primary.OpenAPIRefreshRevision)
	require.Empty(t, primary.ImportDiagnostics)
	retained, err := db.GetToolSetOpenAPISnapshot(ctx, id, generation)
	require.NoError(t, err)
	require.Equal(t, snapshot, retained)
}

// TestRefreshToolSetSourceAuthorizesBeforeReadingDefinition ensures a scoped
// JWT cannot refresh a ToolSet outside its effective update permission.
func TestRefreshToolSetSourceAuthorizesBeforeReadingDefinition(t *testing.T) {
	id := apid.New(apid.PrefixToolSet)
	s, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
	ra := openAPISourceRefreshOperator(id)
	ra.SetPermissions(authschema.PermissionsSingleWithResourceIds("root", "toolsets", "get", id.String()))

	// Allow identifying the logical resource. Reading the generation, using
	// its keys, or making a request would cause an unexpected mock call.
	db.EXPECT().GetToolSet(gomock.Any(), id).Return(&database.ToolSet{Id: id, Namespace: "root"}, nil)
	result, err := s.RefreshToolSetSource(ra.ContextWith(t.Context()), ra, id)
	require.ErrorIs(t, err, ErrNotFound)
	require.Nil(t, result)

	// Cancellation stops before reading even when the actor can update it.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err = s.RefreshToolSetSource(ctx, openAPISourceRefreshOperator(id), id)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
}
