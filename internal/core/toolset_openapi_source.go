package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httpf"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
)

// acquireOpenAPIToolSetSource captures source bytes for an authorized ToolSet
// update. The definition comes from the captured generation. The acquisition
// package bounds the work and prepares every declared fetch before issuing any
// target request. The returned capture is private input to import and storage.
func (s *service) acquireOpenAPIToolSetSource(
	ctx context.Context,
	ra *authcore.RequestAuth,
	toolSet *ToolSet,
	limits openapisource.Limits,
) (*openapisource.Acquired, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if toolSet == nil ||
		toolSet.GetId().IsNil() ||
		toolSet.GetNamespace() == "" ||
		!ra.Allows(toolSet.GetNamespace(), "toolsets", "update", toolSet.GetId().String()) {
		return nil, ErrNotFound
	}

	actor := ra.GetActor()
	if actor.GetId().IsNil() {
		return nil, ErrNotFound
	}

	if contextActor := authcore.ActorFromContext(ctx); contextActor != nil &&
		contextActor.GetId() != actor.GetId() {
		return nil, iface.ErrHTTPClientActorMismatch
	}

	source := toolSet.definition.Source.OpenAPI
	if source == nil {
		return nil, fmt.Errorf("%w: OpenAPI toolset source is required", ErrInvalidArgument)
	}

	return openapisource.Acquire(
		ctx,
		source.Document,
		source.References,
		limits,
		func(ctx context.Context, entries []toolsetschema.OpenAPIReferenceFetch) (openapisource.FetchDocument, error) {
			return s.prepareOpenAPISourceFetches(ctx, ra, toolSet.GetNamespace(), entries)
		},
	)
}

// prepareOpenAPISourceFetches captures a client for each declared address.
// It checks the scope of credential use before the bounded loader sends even
// its first GET. A direct fetch is attributed to the ToolSet and the initiating
// actor. A credentialed fetch inherits its own connection's proxy middleware.
func (s *service) prepareOpenAPISourceFetches(
	ctx context.Context,
	ra *authcore.RequestAuth,
	namespace string,
	entries []toolsetschema.OpenAPIReferenceFetch,
) (openapisource.FetchDocument, error) {
	sends := make(map[string]func(*http.Request) (*http.Response, error), len(entries))
	var directSend func(*http.Request) (*http.Response, error)

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.FetchConnectionRef != nil {
			client, err := s.openAPISourceConnectionClient(ctx, ra, *entry.FetchConnectionRef)
			if err != nil {
				return nil, err
			}
			sends[entry.URL] = client.Do
			continue
		}

		if directSend == nil {
			client, err := httpf.NewDirectClient(s.httpf, httpf.DirectClientOptions{
				Namespace:        namespace,
				RequestType:      httpf.RequestTypeGlobal,
				Actor:            ra.GetActor(),
				DisableRedirects: true,
			})
			if err != nil {
				return nil, fmt.Errorf("prepare direct OpenAPI source client: %w", err)
			}
			directSend = func(request *http.Request) (*http.Response, error) {
				response, _, err := client.Do(request)
				return response, err
			}
		}
		sends[entry.URL] = directSend
	}

	return func(ctx context.Context, entry toolsetschema.OpenAPIReferenceFetch) (*http.Response, error) {
		send, ok := sends[entry.URL]
		if !ok {
			return nil, fmt.Errorf("OpenAPI source address was not prepared")
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, entry.URL, nil)
		if err != nil {
			return nil, fmt.Errorf("invalid OpenAPI source address")
		}
		return send(request)
	}, nil
}

// openAPISourceConnectionClient resolves a reference and checks effective
// proxy access and configured lifecycle on the resulting connection before
// hydrating its definition or creating a client that can apply credentials.
func (s *service) openAPISourceConnectionClient(
	ctx context.Context,
	ra *authcore.RequestAuth,
	reference meta.ObjectReference,
) (iface.HTTPClient, error) {
	row, err := s.db.ResolveConnectionReference(ctx, reference)
	if errors.Is(err, database.ErrNotFound) || errors.Is(err, database.ErrInvalidReference) {
		// Inconsistent ID/name references can reveal protected rows before
		// the permission check. Report them the same way as inaccessible rows.
		return nil, iface.ErrToolSetFetchConnectionNotFound
	}
	if err != nil {
		return nil, err
	}
	if !ra.Allows(row.Namespace, "connections", "proxy", row.Id.String()) {
		return nil, iface.ErrToolSetFetchConnectionNotFound
	}
	if row.State != database.ConnectionStateConfigured {
		return nil, fmt.Errorf("%w: source fetch connection is in state %q", iface.ErrToolSetFetchConnectionUnavailable, row.State)
	}

	connection, err := s.getConnectionForDb(ctx, row)
	if err != nil {
		return nil, err
	}
	return connection.HTTPClient(iface.HTTPClientOptions{
		RequestType:      httpf.RequestTypeProxy,
		Actor:            iface.ActingAs(ra.GetActor()),
		DisableRedirects: true,
	})
}
