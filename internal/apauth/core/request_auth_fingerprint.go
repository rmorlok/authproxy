package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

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

// PermissionFingerprint identifies the actor and grants used to authorize this
// authenticated request. It deliberately excludes token and session identifiers
// so a refreshed JWT with the same authorization can resume a listing.
func (ra *RequestAuth) PermissionFingerprint() (string, error) {
	actor := ra.MustGetActor()
	data, err := json.Marshal(requestAuthFingerprint{
		ActorID:            actor.GetId(),
		ExternalID:         actor.GetExternalId(),
		Namespace:          actor.GetNamespace(),
		Labels:             actor.GetLabels(),
		Annotations:        actor.GetAnnotations(),
		ActorPermissions:   actor.GetPermissions(),
		RequestPermissions: ra.GetPermissions(),
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
