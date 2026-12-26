package iface

import (
	"context"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/common"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
)

// Connector is the hydrated core representation of a logical connector at a
// selected definition generation.
type Connector interface {
	GetId() apid.ID
	GetNamespace() string
	GetName() common.ResourceName
	GetGeneration() uint64
	// GetConnectorState reports the lifecycle shared by every generation.
	GetConnectorState() database.ConnectorState
	// GetGenerationState reports the selected definition's release state.
	GetGenerationState() database.ConnectorGenerationState
	GetHash() string
	GetCreatedAt() time.Time
	GetUpdatedAt() time.Time
	GetLabels() map[string]string
	GetAnnotations() map[string]string
	GetDefinition() *cschema.ConnectorDefinition
	GetResource() *cschema.Connector
	// SetGenerationState controls publication or retirement of the selected definition.
	SetGenerationState(ctx context.Context, state database.ConnectorGenerationState) error
}
