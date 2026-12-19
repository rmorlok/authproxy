package core

import (
	"context"
	"errors"
	"fmt"
	"maps"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util"
)

// toolPermissionResource is the resource on which a Tool verb is granted.
const toolPermissionResource = "connections"

// errToolDefinitionLoad identifies a failed decrypt or decode of a Tool or its
// pinned connector definition. Search can skip that candidate while callers
// acting on a specific Tool still receive the original failure.
var errToolDefinitionLoad = errors.New("tool definition load failed")

// authorizedToolInvocation holds the captured inputs that passed the caller's
// Tool permissions and optional revision precondition. It is private execution
// data, not a descriptor or API response. Authorization does not establish
// connection readiness or compile the Tool for execution.
type authorizedToolInvocation struct {
	// snapshot pins the revision, connection configuration, connector generation,
	// and source identity. Later admission steps must use these captured values
	// rather than rereading mutable records after authorization.
	snapshot *database.ToolExecutionSnapshot

	// definition is decoded from snapshot.Revision.EncryptedDefinition. Both
	// permission checks and eventual execution use this same definition: a new
	// revision cannot substitute different aliases or code after authorization.
	definition toolschema.ToolDefinition

	// actor owns attribution captured at authorization. The lazy HTTP client's
	// middleware must not observe later changes to the request actor's identity
	// or labels. Permissions are consumed above this boundary and are not copied.
	actor *authcore.Actor
}

// authorizeToolInvocation captures a live Tool and authorizes at least one of
// its declared verbs on its connection. Each verb must pass both the actor's
// permissions and any request-level restrictions; proxy permission is not
// required. Missing or unauthorized Tools return ErrNotFound, and only an
// authorized caller can receive ErrToolRevisionChanged for expectedRevision.
//
// The helper decrypts only the captured Tool definition. It does not hydrate a
// connection, resolve credentials, evaluate schemas, or perform upstream I/O.
// The remaining admission and execution steps must consume the returned capture.
func (s *service) authorizeToolInvocation(
	ctx context.Context,
	ra *authcore.RequestAuth,
	id apid.ID,
	expectedRevision *uint64,
) (*authorizedToolInvocation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ra == nil || !ra.IsAuthenticated() {
		return nil, ErrNotFound
	}
	if id.IsNil() || id.ValidatePrefix(apid.PrefixTool) != nil {
		return nil, fmt.Errorf("%w: a tool id is required", ErrInvalidArgument)
	}
	if expectedRevision != nil && *expectedRevision == 0 {
		return nil, fmt.Errorf("%w: expectedRevision must be positive", ErrInvalidArgument)
	}

	snapshot, err := s.db.GetToolExecutionSnapshot(ctx, id)
	if err != nil {
		return nil, mapDatabaseError(err)
	}

	// Stop before decryption if cancellation arrived during the database read.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	plaintext, err := s.encrypt.Decrypt(ctx, snapshot.Revision.EncryptedDefinition)
	if err != nil {
		return nil, fmt.Errorf(
			"%w: failed to decrypt tool %s revision %d: %w",
			errToolDefinitionLoad, id, snapshot.Revision.Revision, err,
		)
	}

	var definition toolschema.ToolDefinition
	if err := util.DecodeJSONStrict(plaintext, &definition); err != nil {
		return nil, fmt.Errorf(
			"%w: failed to decode tool %s revision %d: %w",
			errToolDefinitionLoad, id, snapshot.Revision.Revision, err,
		)
	}

	// Do not grant authorization if cancellation arrived during decryption or
	// decoding, including when a dependency completed without returning an error.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !allowsAnyToolVerb(
		ra,
		snapshot.Connection.Namespace,
		snapshot.Connection.Id,
		definition.Verbs,
	) {
		return nil, ErrNotFound
	}

	// Check the revision only after authorization so a denied caller cannot
	// distinguish a stale descriptor from an unknown Tool ID.
	if expectedRevision != nil && *expectedRevision != snapshot.Revision.Revision {
		return nil, ErrToolRevisionChanged
	}

	actor := *ra.GetActor()
	actor.Labels = maps.Clone(actor.Labels)
	actor.Annotations = maps.Clone(actor.Annotations)
	actor.Permissions = nil

	return &authorizedToolInvocation{
		snapshot:   snapshot,
		definition: definition,
		actor:      &actor,
	}, nil
}

// allowsAnyToolVerb checks each exact alias against the connection's namespace
// and ID. Each call to Allows intersects the actor and JWT for that same alias.
func allowsAnyToolVerb(
	ra *authcore.RequestAuth,
	namespace string,
	connectionID apid.ID,
	verbs []string,
) bool {
	// An empty ID would turn this into an unscoped resource permission check.
	if connectionID.IsNil() {
		return false
	}

	for _, verb := range verbs {
		if ra.Allows(namespace, toolPermissionResource, verb, connectionID.String()) {
			return true
		}
	}

	return false
}
