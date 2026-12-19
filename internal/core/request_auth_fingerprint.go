package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
)

// requestAuthFingerprint captures the principal, permission template data and
// both grant sets used by authorization. Keep the JSON field order and names
// stable for existing notification cache keys.
type requestAuthFingerprint struct {
	ActorID            apid.ID              `json:"actorId"`
	ExternalID         string               `json:"externalId"`
	Namespace          string               `json:"namespace"`
	Labels             map[string]string    `json:"labels,omitempty"`
	Annotations        map[string]string    `json:"annotations,omitempty"`
	ActorPermissions   []aschema.Permission `json:"actorPermissions,omitempty"`
	RequestPermissions []aschema.Permission `json:"requestPermissions,omitempty"`
}

// requestPermissionFingerprint serializes the authorization context of an
// authenticated request. Consumers hash this value to bind cached results or
// continuation tokens to the current principal and permission restrictions.
func requestPermissionFingerprint(ra *authcore.RequestAuth) ([]byte, error) {
	actor := ra.MustGetActor()
	return json.Marshal(requestAuthFingerprint{
		ActorID:            actor.GetId(),
		ExternalID:         actor.GetExternalId(),
		Namespace:          actor.GetNamespace(),
		Labels:             actor.GetLabels(),
		Annotations:        actor.GetAnnotations(),
		ActorPermissions:   actor.GetPermissions(),
		RequestPermissions: ra.GetPermissions(),
	})
}

// sha256Hex returns a fixed-length digest for a serialized fingerprint.
func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
