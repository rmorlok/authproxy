package apply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rmorlok/authproxy/internal/apauth/jwt"
	"github.com/rmorlok/authproxy/internal/apserde"
	"github.com/rmorlok/authproxy/internal/cli/apiclient"
	apiv1alpha1 "github.com/rmorlok/authproxy/internal/schema/api/v1alpha1"
	"github.com/rmorlok/authproxy/internal/schema/registry"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	"github.com/rmorlok/authproxy/internal/util"
)

// DefaultRequestTimeout is the CLI's default deadline for a cluster request.
const DefaultRequestTimeout = apiclient.DefaultRequestTimeout

// ErrRequestFailed reports a transport failure without exposing URLs or other
// potentially sensitive transport details. Callers may retry read-only startup
// preparation; a failed mutation must never be retried automatically.
var ErrRequestFailed = apiclient.ErrRequestFailed

// ErrResourceNotFound identifies HTTP 404 responses and required lookups with
// no matching resource.
var ErrResourceNotFound = apiclient.ErrResourceNotFound

// APIError is the shared HTTP status error for a failed API request.
type APIError = apiclient.APIError

// ClientOptions selects a single cluster service. Timeout zero disables the
// deadline; CLI callers should use DefaultRequestTimeout unless overridden.
type ClientOptions struct {
	APIURL      string
	AdminAPIURL string
	Admin       bool
	Signer      jwt.Signer
	Timeout     time.Duration
}

func (co ClientOptions) ApiNameForErr() string {
	return map[bool]string{
		false: "API",
		true:  "admin API",
	}[co.Admin]
}

// Client supplies ordinary REST operations and batch preparation. Mutations are
// never retried and batches do not imply transactional semantics.
type Client struct {
	api    *apiclient.Client
	scheme *registry.ResourceScheme
}

// NewClient selects the application or Admin API and attaches the request signer.
func NewClient(options ClientOptions) (*Client, error) {
	endpoint := options.APIURL
	if options.Admin {
		endpoint = options.AdminAPIURL
	}

	var authorize func(*http.Request)
	if options.Signer != nil {
		authorize = options.Signer.SignAuthHeader
	}

	api, err := apiclient.NewClient(
		endpoint,
		options.ApiNameForErr(),
		options.Timeout,
		authorize,
	)
	if errors.Is(err, apiclient.ErrAuthorizationRequired) {
		return nil, fmt.Errorf("request signer is required")
	}
	if err != nil {
		return nil, err
	}

	return &Client{
		api:    api,
		scheme: registry.NewResourceScheme(),
	}, nil
}

// LiveResource contains a typed resource and transport redaction information.
// Resource may contain secrets and must not be logged. Redacted means some
// readable values were masked; WriteOnlyFields cannot be compared from GET.
type LiveResource struct {
	Resource        any
	Metadata        meta.ObjectMeta
	Kind            meta.Kind
	Redacted        bool
	WriteOnlyFields []string

	// generationContext is opaque, immutable selection context owned by the
	// resource's registry lifecycle capability and used during finalization.
	generationContext any
}

// Target is a resolved document. Current nil means a namespaced-name lookup
// found no resource; explicit IDs and generation targets never become creates.
type Target struct {
	Document Document
	Current  *LiveResource
}

// checkKind validates that the specified kind is valid against all the resource
// kinds in the registry.
func (c *Client) checkKind(kind meta.Kind) error {
	_, err := resourceType(kind)
	return err
}

// ResolveBatch resolves and validates the complete batch without mutations.
// Check every kind before any requests, then detect aliases resolving to one ID.
func (c *Client) ResolveBatch(
	ctx context.Context,
	documents []Document,
) ([]Target, error) {
	for _, doc := range documents {
		if err := c.checkKind(doc.Kind); err != nil {
			return nil, fmt.Errorf("%s: %w", doc.Source, err)
		}
	}

	var targets []Target
	seen := map[string]string{}

	for _, doc := range documents {
		live, err := c.resolveApplyTarget(ctx, doc)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", doc.Source, err)
		}
		// Tools store connection references by ID. Resolve the authored reference
		// before comparison/history so named references remain idempotent and a
		// changed connection name cannot retarget a prepared batch during execution.
		resolved, err := c.resolveToolConnection(ctx, doc, live)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", doc.Source, err)
		}
		doc = resolved

		target := Target{
			Document: doc,
			Current:  live,
		}

		if live != nil {
			identity := string(live.Kind) + "/" + live.Metadata.ID
			if previous, ok := seen[identity]; ok {
				return nil, fmt.Errorf("%s: duplicate live target; also defined at %s", doc.Source, previous)
			}
			seen[identity] = doc.Source
		}

		// Validate the computed patch rather than submitting a partial desired
		// definition to a REST contract that replaces that entire definition.
		if _, err := Reconcile(target, ReconcileOptions{Overwrite: true}); err != nil {
			return nil, fmt.Errorf("%s: %w", doc.Source, err)
		}

		targets = append(targets, target)
	}

	return targets, nil
}

// pathToOptionalGeneration returns a path to a resource with an optional
// generation. If no generation is specified, it returns the path to just
// the id.
func pathToOptionalGeneration(collection, id string, generation uint64) string {
	path := collection + "/" + url.PathEscape(id)
	if generation != 0 {
		path += "/generations/" + strconv.FormatUint(generation, 10)
	}

	return path
}

// Resolve looks up an ID or exact namespaced name. List filtering is repeated
// locally because server namespace filters may include descendant namespaces.
func (c *Client) Resolve(
	ctx context.Context,
	doc Document,
) (*LiveResource, error) {
	if err := c.checkKind(doc.Kind); err != nil {
		return nil, err
	}

	adapter, _ := resourceType(doc.Kind)
	m := doc.Metadata

	if err := normalizeIdentity(string(doc.Kind), &m, ""); err != nil {
		return nil, err
	}

	id := m.ID
	if doc.Kind == "Namespace" && id == "" {
		id, _ = namespace.PathFromMetadata(m)
	}

	var live *LiveResource
	var err error

	if id != "" {
		live, err = c.get(
			ctx,
			doc.Kind,
			pathToOptionalGeneration(adapter.Collection, id, 0),
		)
		if errors.Is(err, ErrResourceNotFound) &&
			doc.Metadata.ID == "" &&
			doc.Kind == "Namespace" {
			// Namespaces are the only resource type that you can define the id
			// directly, so a lookup by id for a namespace could mean it just
			// hasn't been created yet.
			return nil, nil
		}
	} else {
		live, err = c.findByName(ctx, doc.Kind, adapter.Collection, m)
	}
	if err != nil {
		return nil, err
	}

	if live == nil {
		if doc.Kind == "Connection" || m.Generation != 0 {
			return nil, fmt.Errorf("existing %s target was %w", doc.Kind, ErrResourceNotFound)
		}
		return nil, nil
	}

	if (m.ID != "" && m.ID != live.Metadata.ID) ||
		(m.Name != "" && m.Name != live.Metadata.Name) ||
		(m.Namespace != "" && m.Namespace != live.Metadata.Namespace) {
		// This is a sanity check to make sure we didn't pull the wrong resource
		return nil, fmt.Errorf("resolved resource does not match supplied identity")
	}

	if m.Generation != 0 {
		resolvedID := live.Metadata.ID
		live, err = c.get(
			ctx,
			doc.Kind,
			pathToOptionalGeneration(
				adapter.Collection,
				live.Metadata.ID,
				m.Generation,
			),
		)
		if err != nil {
			return nil, err
		}

		if live.Metadata.ID != resolvedID ||
			live.Metadata.Generation != m.Generation ||
			(m.ID != "" && m.ID != live.Metadata.ID) ||
			(m.Name != "" && m.Name != live.Metadata.Name) ||
			(m.Namespace != "" && m.Namespace != live.Metadata.Namespace) {
			return nil, fmt.Errorf("resolved generation does not match supplied identity")
		}
	}

	return live, nil
}

func (c *Client) findByName(
	ctx context.Context,
	kind meta.Kind,
	collection string,
	m meta.ObjectMeta,
) (*LiveResource, error) {
	query := url.Values{
		"namespace": {m.Namespace},
		"name":      {string(m.Name)},
	}
	seen := map[string]bool{}
	var found *LiveResource

	for {
		data, redacted, err := c.request(
			ctx,
			http.MethodGet,
			collection,
			query,
			nil, // body
		)
		if err != nil {
			return nil, err
		}

		var page apiv1alpha1.ResourceList[json.RawMessage]
		if err := util.DecodeJSONStrict(data, &page); err != nil {
			return nil, fmt.Errorf("invalid resource list response")
		}

		if page.APIVersion != meta.APIVersionV1Alpha1 ||
			page.Kind != apiv1alpha1.ListKind(kind) ||
			page.Items == nil {
			return nil, fmt.Errorf("unexpected resource list response")
		}

		for _, item := range page.Items {
			live, err := c.decodeLive(kind, item, redacted)
			if err != nil {
				return nil, err
			}

			if live.Metadata.Namespace != m.Namespace ||
				live.Metadata.Name != m.Name {
				continue
			}

			if found != nil && found.Metadata.ID != live.Metadata.ID {
				return nil, fmt.Errorf("ambiguous namespaced resource name")
			}

			found = live
		}

		cursor := page.Metadata.Continue
		if cursor == "" {
			if page.Metadata.RemainingItemCount != nil &&
				*page.Metadata.RemainingItemCount > 0 {
				return nil, fmt.Errorf("incomplete resource list response")
			}

			return found, nil
		}

		if seen[cursor] {
			return nil, fmt.Errorf("resource list repeated a pagination cursor")
		}

		seen[cursor] = true
		query = url.Values{"continue": {cursor}}
	}
}

func (c *Client) get(
	ctx context.Context,
	kind meta.Kind,
	path string,
) (*LiveResource, error) {
	data, redacted, err := c.request(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}

	return c.decodeLive(kind, data, redacted)
}

func (c *Client) decodeLive(
	kind meta.Kind,
	data []byte,
	redacted bool,
) (*LiveResource, error) {
	resource, err := c.scheme.DecodeJSON(data)
	if err != nil {
		return nil, fmt.Errorf("invalid %s response fields or types", kind)
	}

	m, actual, err := resourceMetadata(resource)
	if err != nil || actual != kind || m.ID == "" {
		return nil, fmt.Errorf("unexpected resource response identity")
	}

	if m.Name == "" || (kind != "Namespace" && m.Namespace == "") {
		return nil, fmt.Errorf("incomplete response identity")
	}

	normalized := m
	if err := normalizeIdentity(string(kind), &normalized, ""); err != nil {
		return nil, fmt.Errorf("invalid response identity")
	}

	if normalized.Name != m.Name || normalized.Namespace != m.Namespace {
		return nil, fmt.Errorf("incomplete response identity")
	}
	if err := apserde.ValidateNoRedactedPlaceholders(resource); err != nil {
		redacted = true
	}
	live := &LiveResource{Resource: resource, Metadata: m, Kind: kind, Redacted: redacted}
	for _, path := range apserde.WriteOnlyPaths(resource) {
		live.WriteOnlyFields = append(live.WriteOnlyFields, strings.Join(path, "."))
	}

	return live, nil
}

// request includes the redaction bit apply needs to compare live resources.
func (c *Client) request(
	ctx context.Context,
	method, path string,
	query url.Values,
	body []byte,
) (data []byte, redacted bool, err error) {
	data, headers, err := c.api.Request(ctx, method, path, query, body)
	if err != nil {
		return nil, false, err
	}
	return data, headers.Get(apserde.RedactedHeader) == "true", nil
}

func (c *Client) createBody(doc Document) ([]byte, error) {
	if err := c.checkKind(doc.Kind); err != nil {
		return nil, err
	}

	if doc.Kind == "Connection" {
		// Connection is not currently supported for create
		return nil, fmt.Errorf("Connection creation requires setup actions")
	}

	if doc.Metadata.ID != "" || doc.Metadata.Generation != 0 {
		return nil, fmt.Errorf("explicit ID or generation targets cannot be created")
	}

	data, err := json.Marshal(doc.Object)
	if err != nil {
		return nil, fmt.Errorf("cannot encode resource")
	}

	resource, err := c.scheme.DecodeJSON(data)
	if err != nil {
		return nil, fmt.Errorf("invalid create resource")
	}

	m, kind, err := resourceMetadata(resource)
	if err != nil || kind != doc.Kind {
		return nil, fmt.Errorf("create kind mismatch")
	}

	if m.Name == "" {
		return nil, fmt.Errorf("create requires a resource name")
	}

	if err := apserde.ValidateNoRedactedPlaceholders(resource); err != nil {
		return nil, fmt.Errorf("redacted placeholders cannot be submitted")
	}

	descriptor, _ := resourceType(kind)
	if err := descriptor.ValidateResource(resource, meta.ValidationModeCreate); err != nil {
		return nil, fmt.Errorf("%s create failed semantic validation", kind)
	}

	return data, nil
}

// Create sends one validated resource. Batch execution and create-race handling
// belong to the executor; this method never retries a POST.
func (c *Client) Create(
	ctx context.Context,
	doc Document,
) (*LiveResource, error) {
	body, err := c.createBody(doc)
	if err != nil {
		return nil, err
	}

	adapter, _ := resourceType(doc.Kind)

	data, redacted, err := c.request(
		ctx,
		http.MethodPost,
		adapter.Collection,
		nil, // query
		body,
	)
	if err != nil {
		return nil, err
	}

	return c.decodeLive(doc.Kind, data, redacted)
}

// Update submits a calculated canonical patch against a previously resolved
// resource. It never derives a patch from a redacted server response.
func (c *Client) Update(
	ctx context.Context,
	target Target,
	patch []byte,
) (*LiveResource, error) {
	if target.Current == nil {
		return nil, fmt.Errorf("update requires a resolved resource")
	}

	kind := target.Document.Kind
	if err := c.checkKind(kind); err != nil {
		return nil, err
	}

	if _, err := decodePatch(kind, patch, target.Current.Resource); err != nil {
		return nil, err
	}

	adapter, _ := resourceType(kind)
	data, redacted, err := c.request(
		ctx,
		http.MethodPatch,
		pathToOptionalGeneration(
			adapter.Collection,
			target.Current.Metadata.ID,
			target.Document.Metadata.Generation,
		),
		nil, // query
		patch,
	)
	if err != nil {
		return nil, err
	}

	return c.decodeLive(kind, data, redacted)
}
