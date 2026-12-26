package routes

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	apauthcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	actorschema "github.com/rmorlok/authproxy/internal/schema/resources/actor"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	connectorschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	keyschema "github.com/rmorlok/authproxy/internal/schema/resources/key"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	namespaceschema "github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	ratelimitschema "github.com/rmorlok/authproxy/internal/schema/resources/rate_limit"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
)

// resourceEventMaxFilterIds is the most ids one resourceId or actorId filter
// accepts, which bounds the query and the continue token.
const resourceEventMaxFilterIds = 100

// Continue token formats. Tokens are saved by clients for a long time, so an
// incompatible change needs a new version.
const (
	// resourceEventTokenForward is a position for reading in stream order.
	resourceEventTokenForward = 1

	// resourceEventTokenBackward is a position for reading newest first. It is a
	// separate version so that a server that only knows forward tokens, such as
	// during a rolling upgrade, rejects one instead of reading it as the start
	// of the stream.
	resourceEventTokenBackward = 2
)

// resourceEventKinds maps the kind recorded with a change to its public kind.
var resourceEventKinds = map[database.ResourceChangeKind]meta.Kind{
	database.ResourceChangeKindActor:      actorschema.ActorKind,
	database.ResourceChangeKindConnection: connectionschema.ConnectionKind,
	database.ResourceChangeKindConnector:  connectorschema.ConnectorKind,
	database.ResourceChangeKindKey:        keyschema.KeyKind,
	database.ResourceChangeKindNamespace:  namespaceschema.NamespaceKind,
	database.ResourceChangeKindRateLimit:  ratelimitschema.RateLimitKind,
	database.ResourceChangeKindTool:       toolschema.ToolKind,
	database.ResourceChangeKindToolSet:    toolsetschema.ToolSetKind,
}

// resourceEventAspects pairs each recorded aspect with its public name, in the
// order names appear on an event.
var resourceEventAspects = []struct {
	aspect database.ResourceChangeAspects
	name   schemaapi.ResourceEventChange
}{
	{database.ResourceChangeAspectCreated, schemaapi.ResourceEventChangeCreated},
	{database.ResourceChangeAspectState, schemaapi.ResourceEventChangeState},
	{database.ResourceChangeAspectLabels, schemaapi.ResourceEventChangeLabels},
	{database.ResourceChangeAspectSpec, schemaapi.ResourceEventChangeSpec},
	{database.ResourceChangeAspectDeleted, schemaapi.ResourceEventChangeDeleted},
	{database.ResourceChangeAspectAnnotations, schemaapi.ResourceEventChangeAnnotations},
	{database.ResourceChangeAspectMembership, schemaapi.ResourceEventChangeMembership},
}

// resourceEventFilters are the caller's filters in their public form. They can
// only narrow what the caller's permissions allow.
type resourceEventFilters struct {
	Kinds   []string `json:"kinds,omitempty"`
	Changes []string `json:"changes,omitempty"`

	// Namespace is nil when omitted. A supplied empty value is invalid rather
	// than the same as omitted, which would select every permitted namespace.
	Namespace *string `json:"namespace,omitempty"`

	ResourceIds []string `json:"resourceIds,omitempty"`
	ActorIds    []string `json:"actorIds,omitempty"`
}

// isEmpty reports whether no filter is set.
func (f resourceEventFilters) isEmpty() bool {
	return len(f.Kinds) == 0 && len(f.Changes) == 0 && f.Namespace == nil &&
		len(f.ResourceIds) == 0 && len(f.ActorIds) == 0
}

// query validates the filters and converts them to a database query, which
// the caller completes with the window and grants. Namespace is validated here
// but applied through the grants. Errors are safe to return to the caller.
func (f resourceEventFilters) query() (database.ResourceEventQuery, error) {
	var q database.ResourceEventQuery

	for _, name := range f.Kinds {
		found := false
		for changeKind, kind := range resourceEventKinds {
			// Ignoring case accepts both Connection, as responses spell it, and
			// connection.
			if strings.EqualFold(name, string(kind)) {
				found = true
				if !slices.Contains(q.Kinds, changeKind) {
					q.Kinds = append(q.Kinds, changeKind)
				}
			}
		}
		if !found {
			return q, fmt.Errorf("invalid kind %q", name)
		}
	}

	for _, name := range f.Changes {
		found := false
		for _, aspect := range resourceEventAspects {
			if name == string(aspect.name) {
				found = true
				q.AnyAspects |= aspect.aspect
			}
		}
		if !found {
			return q, fmt.Errorf("invalid changes value %q", name)
		}
	}

	if f.Namespace != nil {
		if err := namespaceschema.ValidateMatcher(*f.Namespace); err != nil {
			return q, fmt.Errorf("invalid namespace: %w", err)
		}
	}

	if len(f.ResourceIds) > resourceEventMaxFilterIds {
		return q, fmt.Errorf("at most %d resourceId values are allowed", resourceEventMaxFilterIds)
	}
	for _, value := range f.ResourceIds {
		// A namespace's id is its path, but its events are stored without one.
		if namespaceschema.ValidatePath(value) == nil {
			q.NamespacePaths = append(q.NamespacePaths, value)
			continue
		}
		id, err := apid.Parse(value)
		if err != nil || id.IsNil() {
			return q, fmt.Errorf("invalid resourceId %q", value)
		}
		q.ResourceIds = append(q.ResourceIds, id)
	}

	if len(f.ActorIds) > resourceEventMaxFilterIds {
		return q, fmt.Errorf("at most %d actorId values are allowed", resourceEventMaxFilterIds)
	}
	for _, value := range f.ActorIds {
		id, err := apid.Parse(value)
		// An empty id parses and passes the prefix check, but matches nothing.
		if err != nil || id.IsNil() || id.ValidatePrefix(apid.PrefixActor) != nil {
			return q, fmt.Errorf("invalid actorId %q", value)
		}
		q.ActorIds = append(q.ActorIds, id)
	}

	return q, nil
}

// permitted reports whether grants could cover any event that these filters
// select by resource. grants must already be narrowed by the namespace filter,
// and query must be the converted form of f. It doesn't say whether such events
// exist, so it reveals only what the caller's own permissions are.
func (f resourceEventFilters) permitted(
	query database.ResourceEventQuery,
	grants []apauthcore.ResourceGrant,
) bool {
	for _, grant := range grants {
		if len(query.ResourceIds) == 0 && len(query.NamespacePaths) == 0 {
			return true
		}
		for _, id := range query.ResourceIds {
			if len(grant.ResourceIds) == 0 || slices.Contains(grant.ResourceIds, string(id)) {
				return true
			}
		}
		for _, path := range query.NamespacePaths {
			// A namespace's events have no id, so a grant limited to ids never
			// covers them.
			if len(grant.ResourceIds) == 0 && namespaceschema.Matches(grant.NamespaceMatcher, path) {
				return true
			}
		}
	}
	return false
}

// resourceEventPosition is the content of a continue token: how far a reader
// has got, and its filters.
//
// Unlike other list cursors it is neither encrypted nor bound to the caller's
// permissions. It only holds what the caller could send as parameters, and
// permissions are applied again on every request, so a forged token gains
// nothing. A reader saves it for days, and it has to stay valid when its
// actor's grants change or encryption keys rotate.
type resourceEventPosition struct {
	Version int `json:"v"`

	// After is the last sequence a reader going forward has covered. It is
	// unused when Before is set.
	After int64 `json:"after"`

	// Before is the lowest sequence a reader going backward, newest first, has
	// covered: the next page holds events below it. 0 means the reader is going
	// forward, since sequences start at 1.
	Before int64 `json:"before,omitempty"`

	Filters resourceEventFilters `json:"filters"`
}

// backward reports whether the reader is going from newest to oldest.
func (p resourceEventPosition) backward() bool {
	return p.Before > 0
}

// encode returns the position as a URL-safe continue token.
func (p resourceEventPosition) encode() (string, error) {
	p.Version = resourceEventTokenForward
	if p.backward() {
		p.Version = resourceEventTokenBackward
	}
	data, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("failed to encode resource event position: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

// decodeResourceEventPosition reads a continue token. Its filters still need
// validating, because a client can send any content.
func decodeResourceEventPosition(token string) (resourceEventPosition, error) {
	var p resourceEventPosition
	data, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return p, fmt.Errorf("failed to decode continue token: %w", err)
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, fmt.Errorf("failed to decode continue token: %w", err)
	}
	switch p.Version {
	case resourceEventTokenForward:
		if p.After < 0 || p.Before != 0 {
			return p, errors.New("continue token has an invalid forward position")
		}
	case resourceEventTokenBackward:
		if p.Before < 1 || p.After != 0 {
			return p, errors.New("continue token has an invalid backward position")
		}
	default:
		return p, fmt.Errorf("unsupported continue token version %d", p.Version)
	}
	return p, nil
}
