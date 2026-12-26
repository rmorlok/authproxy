package core

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/auth_methods"
	apiKeyMock "github.com/rmorlok/authproxy/internal/auth_methods/api_key/mock"
	authMock "github.com/rmorlok/authproxy/internal/auth_methods/mock"
	"github.com/rmorlok/authproxy/internal/core/iface"
	coreMock "github.com/rmorlok/authproxy/internal/core/mock"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/httpf"
	authschema "github.com/rmorlok/authproxy/internal/schema/auth"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	connectorschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

// openAPISourceTestToolSet supplies a captured generation with explicit source
// declarations and a namespace independent of its acquisition connections.
func openAPISourceTestToolSet(document *toolsetschema.OpenAPIDocument, refs ...toolsetschema.OpenAPIReferenceFetch) *ToolSet {
	return &ToolSet{
		logical: database.ToolSet{Id: apid.New(apid.PrefixToolSet), Namespace: "root.product"},
		definition: toolsetschema.ToolSetDefinition{Source: toolsetschema.ToolSetSource{
			OpenAPI: &toolsetschema.OpenAPISource{
				Document:   document,
				References: &toolsetschema.OpenAPIReferenceConfig{Fetch: refs},
			},
		}},
	}
}

// openAPISourceTestLimits bounds each scenario without depending on the wall clock.
func openAPISourceTestLimits() openapisource.Limits {
	return openapisource.Limits{MaxDocumentBytes: 1024, MaxTotalBytes: 4096, MaxReferences: 4, Timeout: time.Minute}
}

// openAPISourceTestAuth builds an operator with the supplied base grants.
func openAPISourceTestAuth(permissions []authschema.Permission) *authcore.RequestAuth {
	return authcore.NewAuthenticatedRequestAuth(&authcore.Actor{
		Id:          apid.New(apid.PrefixActor),
		Namespace:   "root",
		Permissions: permissions,
	})
}

// openAPISourceTestTransport substitutes a finite target while observing the
// attribution snapshot built by the real HTTP factory.
type openAPISourceTestTransport func(httpf.RequestInfo, *http.Request) (*http.Response, error)

// NewRoundTripper retains captured request metadata for each outgoing fetch.
func (f openAPISourceTestTransport) NewRoundTripper(info httpf.RequestInfo, _ http.RoundTripper) http.RoundTripper {
	return openAPISourceTestRoundTrip(func(req *http.Request) (*http.Response, error) {
		return f(info, req)
	})
}

// openAPISourceTestRoundTrip adapts a fixture to the standard HTTP transport.
type openAPISourceTestRoundTrip func(*http.Request) (*http.Response, error)

// RoundTrip forwards the captured request to the test fixture.
func (f openAPISourceTestRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestAcquireOpenAPIToolSetSourceRequiresUpdate keeps both direct and connected
// requests behind the exact ToolSet update grant.
func TestAcquireOpenAPIToolSetSourceRequiresUpdate(t *testing.T) {
	toolSet := openAPISourceTestToolSet(&toolsetschema.OpenAPIDocument{
		URL: util.ToPtr("https://documents.example.test/openapi.json"),
	})
	update := authschema.PermissionsSingleWithResourceIds(toolSet.GetNamespace(), "toolsets", "update", toolSet.GetId().String())
	wrongID := authschema.PermissionsSingleWithResourceIds(toolSet.GetNamespace(), "toolsets", "update", apid.New(apid.PrefixToolSet).String())
	wrongNamespace := authschema.PermissionsSingleWithResourceIds("root.other", "toolsets", "update", toolSet.GetId().String())
	jwtDenial := openAPISourceTestAuth(update)
	jwtDenial.SetPermissions(wrongID)

	for _, tc := range []struct {
		name string
		auth *authcore.RequestAuth
	}{
		{name: "anonymous", auth: authcore.NewUnauthenticatedRequestAuth()},
		{name: "wrong ToolSet ID", auth: openAPISourceTestAuth(wrongID)},
		{name: "wrong ToolSet namespace", auth: openAPISourceTestAuth(wrongNamespace)},
		{name: "JWT restricts update", auth: jwtDenial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Unconfigured dependencies prove the rejection precedes lookup and HTTP.
			s := &service{}
			acquired, err := s.acquireOpenAPIToolSetSource(t.Context(), tc.auth, toolSet, openAPISourceTestLimits())
			require.ErrorIs(t, err, ErrNotFound)
			require.Nil(t, acquired)
		})
	}

	// Request context attribution must agree with the authorized operator.
	operator := openAPISourceTestAuth(update)
	ctx := openAPISourceTestAuth(update).ContextWith(t.Context())
	s := &service{}
	acquired, err := s.acquireOpenAPIToolSetSource(ctx, operator, toolSet, openAPISourceTestLimits())
	require.ErrorIs(t, err, iface.ErrHTTPClientActorMismatch)
	require.Nil(t, acquired)
}

// TestAcquireOpenAPIToolSetSourceRejectsUnavailableConnection checks that a
// denied or nonconfigured reference stops the entire plan before the first GET.
func TestAcquireOpenAPIToolSetSourceRejectsUnavailableConnection(t *testing.T) {
	connection := &database.Connection{
		Id: apid.New(apid.PrefixConnection), Namespace: "root.documents", State: database.ConnectionStateDisabled,
	}
	connectionRef := connectionschema.NewConnectionReference(connection.Id)
	toolSet := openAPISourceTestToolSet(&toolsetschema.OpenAPIDocument{
		URL: util.ToPtr("https://documents.example.test/openapi.json"),
	}, toolsetschema.OpenAPIReferenceFetch{
		URL:                "https://schemas.example.test/private.json?key=private-query",
		FetchConnectionRef: &connectionRef,
	})
	update := authschema.PermissionsSingleWithResourceIds(toolSet.GetNamespace(), "toolsets", "update", toolSet.GetId().String())
	proxy := authschema.PermissionsSingleWithResourceIds(connection.Namespace, "connections", "proxy", connection.Id.String())
	get := authschema.PermissionsSingleWithResourceIds(connection.Namespace, "connections", "get", connection.Id.String())
	wrongConnection := authschema.PermissionsSingleWithResourceIds(connection.Namespace, "connections", "proxy", apid.New(apid.PrefixConnection).String())
	wrongNamespace := authschema.PermissionsSingleWithResourceIds(toolSet.GetNamespace(), "connections", "proxy", connection.Id.String())

	for _, tc := range []struct {
		name             string
		base             []authschema.Permission
		jwt              []authschema.Permission
		dbErr            error
		unavailableState database.ConnectionState
	}{
		{name: "read alone", base: append(update, get...)},
		{name: "wrong connection ID", base: append(update, wrongConnection...)},
		{name: "ToolSet namespace grant", base: append(update, wrongNamespace...)},
		{name: "JWT excludes acquisition connection", base: append(update, proxy...), jwt: append(update, wrongConnection...)},
		{name: "missing connection", base: append(update, proxy...), dbErr: database.ErrNotFound},
		{name: "mismatched connection reference", base: append(update, proxy...), dbErr: fmt.Errorf("%w: private-query", database.ErrInvalidReference)},
		{name: "setup connection", base: append(update, proxy...), unavailableState: database.ConnectionStateSetup},
		{name: "disabled connection", base: append(update, proxy...), unavailableState: database.ConnectionStateDisabled},
		{name: "disconnecting connection", base: append(update, proxy...), unavailableState: database.ConnectionStateDisconnecting},
		{name: "disconnected connection", base: append(update, proxy...), unavailableState: database.ConnectionStateDisconnected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, _, _, _, _ := FullMockService(t, gomock.NewController(t))
			ra := openAPISourceTestAuth(tc.base)
			ra.SetPermissions(tc.jwt)
			s.httpf = httpf.CreateFactory(nil, nil, openAPISourceTestTransport(func(_ httpf.RequestInfo, _ *http.Request) (*http.Response, error) {
				t.Fatal("an unusable connection must stop acquisition before any source request")
				return nil, nil
			}), nil)

			// The source grant is based on the resolved row. Strict mocks permit
			// that lookup but reject hydration for denied or nonconfigured rows.
			row := util.ToPtr(*connection)
			if tc.unavailableState != "" {
				row.State = tc.unavailableState
			}
			if tc.dbErr != nil {
				row = nil
			}
			db.EXPECT().ResolveConnectionReference(gomock.Any(), connectionRef).Return(row, tc.dbErr)
			acquired, err := s.acquireOpenAPIToolSetSource(t.Context(), ra, toolSet, openAPISourceTestLimits())
			if tc.unavailableState == "" {
				// Permission refusals hide the disabled row's lifecycle state.
				require.ErrorIs(t, err, iface.ErrToolSetFetchConnectionNotFound)
			} else {
				require.ErrorIs(t, err, iface.ErrToolSetFetchConnectionUnavailable)
				require.ErrorContains(t, err, string(tc.unavailableState))
			}
			require.NotContains(t, err.Error(), "private-query")
			require.Nil(t, acquired)
		})
	}
}

// TestAcquireOpenAPIToolSetSourceFetchesWithIndependentCredentials exercises
// the real configured transports with fake upstream responses and credentials.
func TestAcquireOpenAPIToolSetSourceFetchesWithIndependentCredentials(t *testing.T) {
	const (
		rootURL      = "https://documents.example.test/openapi.json?version=current"
		publicURL    = "https://schemas.example.test/public.json"
		privateURL   = "https://schemas.example.test/private.json"
		rootBytes    = `{"openapi":"3.1.0","paths":{}}`
		publicBytes  = `{"type":"string"}`
		privateBytes = `{"type":"integer"}`
	)
	root := &database.Connection{
		Id: apid.New(apid.PrefixConnection), Namespace: "root.documents", State: database.ConnectionStateConfigured,
		ConnectorId: apid.New(apid.PrefixConnector), ConnectorGeneration: 3,
	}
	private := &database.Connection{
		Id: apid.New(apid.PrefixConnection), Namespace: "root.schemas", State: database.ConnectionStateConfigured,
		ConnectorId: apid.New(apid.PrefixConnector), ConnectorGeneration: 2,
	}
	rootRef := connectionschema.NewConnectionReference(root.Id)
	privateRef := connectionschema.NewConnectionReference(private.Id)
	toolSet := openAPISourceTestToolSet(
		&toolsetschema.OpenAPIDocument{URL: util.ToPtr(rootURL), FetchConnectionRef: &rootRef},
		toolsetschema.OpenAPIReferenceFetch{URL: publicURL},
		toolsetschema.OpenAPIReferenceFetch{URL: privateURL, FetchConnectionRef: &privateRef},
	)
	grants := authschema.PermissionsSingleWithResourceIds(toolSet.GetNamespace(), "toolsets", "update", toolSet.GetId().String())
	grants = append(grants, authschema.PermissionsSingleWithResourceIds(root.Namespace, "connections", "proxy", root.Id.String())...)
	grants = append(grants, authschema.PermissionsSingleWithResourceIds(private.Namespace, "connections", "proxy", private.Id.String())...)
	ra := openAPISourceTestAuth(grants)
	ra.SetPermissions(grants)
	ctx := ra.ContextWith(t.Context())
	ctrl := gomock.NewController(t)
	s, db, _, _, _, encrypt := FullMockService(t, ctrl)
	definition := connectorschema.ConnectorDefinition{
		DisplayName: "Source",
		Auth:        &connectorschema.Auth{InnerVal: &connectorschema.AuthApiKey{Type: connectorschema.AuthTypeAPIKey}},
	}
	authFactory := apiKeyMock.NewMockFactory(ctrl)
	s.authMethodFactories[connectorschema.AuthTypeAPIKey] = authFactory
	var resolved []apid.ID
	for _, tc := range []struct {
		connection *database.Connection
		ref        meta.ObjectReference
		credential string
	}{
		{connection: root, ref: rootRef, credential: "Bearer root-document"},
		{connection: private, ref: privateRef, credential: "Bearer private-schema"},
	} {
		db.EXPECT().ResolveConnectionReference(gomock.Any(), tc.ref).DoAndReturn(func(fetchCtx context.Context, _ meta.ObjectReference) (*database.Connection, error) {
			_, bounded := fetchCtx.Deadline()
			require.True(t, bounded)
			resolved = append(resolved, tc.connection.Id)
			return tc.connection, nil
		})
		coreMock.MockConnectorRetrival(ctx, db, encrypt, connectorResourceForMock(
			tc.connection.ConnectorId, tc.connection.ConnectorGeneration, database.ConnectorGenerationStatePrimary, nil, definition,
		))
		auth := authMock.NewMockAuthenticator(ctrl)
		auth.EXPECT().Resolve(gomock.Any()).Return(auth_methods.AuthApplication{
			Headers: map[string]string{"Authorization": tc.credential},
		}, nil)
		authFactory.EXPECT().NewAuthenticator(gomock.Any()).DoAndReturn(func(c iface.Connection) auth_methods.Authenticator {
			require.Equal(t, tc.connection.Id, c.GetId())
			require.Equal(t, tc.connection.ConnectorGeneration, c.GetConnectorGeneration())
			return auth
		})
	}

	expected := []struct {
		url, namespace, credential, body string
		connectionID                     apid.ID
		requestType                      httpf.RequestType
	}{
		{rootURL, root.Namespace, "Bearer root-document", rootBytes, root.Id, httpf.RequestTypeProxy},
		{publicURL, toolSet.GetNamespace(), "", publicBytes, apid.Nil, httpf.RequestTypeGlobal},
		{privateURL, private.Namespace, "Bearer private-schema", privateBytes, private.Id, httpf.RequestTypeProxy},
	}
	var sends int
	s.httpf = httpf.CreateFactory(nil, nil, openAPISourceTestTransport(func(info httpf.RequestInfo, req *http.Request) (*http.Response, error) {
		// Resolve and authorize the whole request set before sending anything.
		require.ElementsMatch(t, []apid.ID{root.Id, private.Id}, resolved)
		require.Less(t, sends, len(expected))
		want := expected[sends]
		sends++
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, want.url, req.URL.String())
		require.Equal(t, want.credential, req.Header.Get("Authorization"))
		require.Equal(t, want.namespace, info.Namespace)
		require.Equal(t, want.connectionID, info.ConnectionId)
		require.Equal(t, want.requestType, info.Type)
		require.Equal(t, ra.GetActor().Id.String(), info.Labels["apxy/act/-/id"])
		_, bounded := req.Context().Deadline()
		require.True(t, bounded)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(want.body))}, nil
	}), nil).ForRequestInfo(httpf.RequestInfo{
		Namespace: "root.unrelated", ConnectionId: apid.New(apid.PrefixConnection), Type: httpf.RequestTypeProbe,
	})

	// The capture keeps the separate response bytes using the declared URIs.
	acquired, err := s.acquireOpenAPIToolSetSource(ctx, ra, toolSet, openAPISourceTestLimits())
	require.NoError(t, err)
	require.Equal(t, len(expected), sends)
	require.Equal(t, rootURL, acquired.DocumentURI)
	require.Equal(t, []byte(rootBytes), acquired.Document)
	require.Equal(t, map[string][]byte{publicURL: []byte(publicBytes), privateURL: []byte(privateBytes)}, acquired.References)
}

// TestAcquireOpenAPIToolSetSourceStopsAtRedirect ensures that each authorized
// source can fetch only its declared URL, including when it uses a connection.
func TestAcquireOpenAPIToolSetSourceStopsAtRedirect(t *testing.T) {
	const source = "https://documents.example.test/openapi.json"
	for _, tc := range []struct {
		name          string
		useConnection bool
	}{
		{name: "direct"},
		{name: "connection", useConnection: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, db, _, _, _, encrypt := FullMockService(t, gomock.NewController(t))
			document := &toolsetschema.OpenAPIDocument{URL: util.ToPtr(source)}
			toolSet := openAPISourceTestToolSet(document)
			grants := authschema.PermissionsSingleWithResourceIds(toolSet.GetNamespace(), "toolsets", "update", toolSet.GetId().String())
			var connectionID apid.ID
			if tc.useConnection {
				// Exercise the configured proxy transport with a real connection
				// view and an authenticator that needs no credential fixture.
				connection := &database.Connection{
					Id: apid.New(apid.PrefixConnection), Namespace: "root.documents", State: database.ConnectionStateConfigured,
					ConnectorId: apid.New(apid.PrefixConnector), ConnectorGeneration: 2,
				}
				connectionID = connection.Id
				ref := connectionschema.NewConnectionReference(connection.Id)
				document.FetchConnectionRef = &ref
				grants = append(grants, authschema.PermissionsSingleWithResourceIds(connection.Namespace, "connections", "proxy", connection.Id.String())...)
				db.EXPECT().ResolveConnectionReference(gomock.Any(), ref).Return(connection, nil)
				coreMock.MockConnectorRetrival(ctx, db, encrypt, connectorResourceForMock(
					connection.ConnectorId, connection.ConnectorGeneration, database.ConnectorGenerationStatePrimary, nil,
					connectorschema.ConnectorDefinition{DisplayName: "Source", Auth: connectorschema.NewNoAuth()},
				))
			}
			body := &connectionHTTPClientTestBody{reader: strings.NewReader("private-redirect-body")}
			var sends int
			s.httpf = httpf.CreateFactory(nil, nil, openAPISourceTestTransport(func(info httpf.RequestInfo, req *http.Request) (*http.Response, error) {
				sends++
				require.Equal(t, source, req.URL.String())
				require.Equal(t, connectionID, info.ConnectionId)
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"https://unlisted.example.test/private-destination"}},
					Body:       body,
				}, nil
			}), nil)

			// Stop at the redirect and discard its private response without reading it.
			acquired, err := s.acquireOpenAPIToolSetSource(ctx, openAPISourceTestAuth(grants), toolSet, openAPISourceTestLimits())
			require.ErrorContains(t, err, "HTTP 302")
			require.NotContains(t, err.Error(), "private-")
			require.Nil(t, acquired)
			require.Equal(t, 1, sends)
			require.Zero(t, body.reads.Load())
			require.EqualValues(t, 1, body.closes.Load())
		})
	}
}

// TestAcquireOpenAPIToolSetSourceBoundsConnectorHydration checks that the
// same acquisition context also cancels connector definition decryption.
func TestAcquireOpenAPIToolSetSourceBoundsConnectorHydration(t *testing.T) {
	connection := &database.Connection{
		Id: apid.New(apid.PrefixConnection), Namespace: "root.documents", State: database.ConnectionStateConfigured,
		ConnectorId: apid.New(apid.PrefixConnector), ConnectorGeneration: 4,
	}
	ref := connectionschema.NewConnectionReference(connection.Id)
	toolSet := openAPISourceTestToolSet(&toolsetschema.OpenAPIDocument{
		URL: util.ToPtr("https://documents.example.test/openapi.json"), FetchConnectionRef: &ref,
	})
	grants := authschema.PermissionsSingleWithResourceIds(toolSet.GetNamespace(), "toolsets", "update", toolSet.GetId().String())
	grants = append(grants, authschema.PermissionsSingleWithResourceIds(connection.Namespace, "connections", "proxy", connection.Id.String())...)
	ra := openAPISourceTestAuth(grants)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, db, _, _, _, encrypt := FullMockService(t, gomock.NewController(t))
	definition := encfield.EncryptedField{ID: "dek_test", Data: "encrypted-definition"}
	db.EXPECT().ResolveConnectionReference(gomock.Any(), ref).Return(connection, nil)
	db.EXPECT().GetConnectorGeneration(gomock.Any(), connection.ConnectorId, connection.ConnectorGeneration).Return(&database.ConnectorWithDefinition{
		Id: connection.ConnectorId, Generation: connection.ConnectorGeneration, EncryptedDefinition: definition,
	}, nil)
	encrypt.EXPECT().DecryptString(gomock.Any(), definition).DoAndReturn(func(decryptCtx context.Context, _ encfield.EncryptedField) (string, error) {
		// Cancel while decrypting and verify that the same context can interrupt it.
		_, bounded := decryptCtx.Deadline()
		require.True(t, bounded)
		cancel()
		require.ErrorIs(t, decryptCtx.Err(), context.Canceled)
		return "", decryptCtx.Err()
	})

	// No transport expectations allow a request after aborted preparation.
	acquired, err := s.acquireOpenAPIToolSetSource(ctx, ra, toolSet, openAPISourceTestLimits())
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, acquired)
}
