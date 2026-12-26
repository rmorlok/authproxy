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

	// Invalid provider content leaves the previous snapshot and revision intact.
	body = `{"openapi": "3.1.0", "private-upstream-body":`
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private-")
	retained, err := db.GetToolSetOpenAPISnapshot(ctx, id, generation)
	require.NoError(t, err)
	require.Equal(t, last, retained)
	require.Equal(t, 4, sends)

	// The action enforces the configured document cap before attaching anything.
	body = `{"openapi":"3.1.0","info":{"title":"Calendar","version":"3"},"paths":{}}`
	reportedLength = openAPISourceDocumentBytes + 1
	_, err = s.RefreshToolSetSource(ctx, ra, id)
	require.ErrorContains(t, err, "acquisition byte limit")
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
