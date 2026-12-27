package mock

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/common"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
)

// Connector presents one definition generation of a logical test connector.
type Connector struct {
	Id              apid.ID
	Namespace       string
	Name            common.ResourceName
	Generation      uint64
	ConnectorState  database.ConnectorState
	GenerationState database.ConnectorGenerationState
	Type            string
	Hash            string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	Labels          map[string]string
	Annotations     map[string]string
	Definition      *cschema.ConnectorDefinition
}

func (m *Connector) GetId() apid.ID {
	return m.Id
}

func (m *Connector) GetNamespace() string {
	return m.Namespace
}

func (m *Connector) GetName() common.ResourceName {
	return m.Name
}

func (m *Connector) GetGeneration() uint64 {
	return m.Generation
}

// singleGenerationConnectorState infers lifecycle for fixtures representing a
// single release. A generation left active after demotion has no primary.
func singleGenerationConnectorState(state database.ConnectorGenerationState) database.ConnectorState {
	switch state {
	case database.ConnectorGenerationStateDraft:
		return database.ConnectorStateDraft
	case database.ConnectorGenerationStateActive, database.ConnectorGenerationStateArchived:
		return database.ConnectorStateArchived
	default:
		return database.ConnectorStateActive
	}
}

// GetConnectorState uses an explicit lifecycle for fixtures with multiple
// generations or destruction in progress.
func (m *Connector) GetConnectorState() database.ConnectorState {
	if m.ConnectorState == "" {
		return singleGenerationConnectorState(m.GenerationState)
	}
	return m.ConnectorState
}

// GetGenerationState returns the release state of the mocked generation.
func (m *Connector) GetGenerationState() database.ConnectorGenerationState {
	return m.GenerationState
}

func (m *Connector) GetType() string {
	return m.Type
}

func (m *Connector) GetHash() string {
	return m.Hash
}

func (m *Connector) GetCreatedAt() time.Time {
	return m.CreatedAt
}

func (m *Connector) GetUpdatedAt() time.Time {
	return m.UpdatedAt
}

func (m *Connector) GetLabels() map[string]string {
	return m.Labels
}

func (m *Connector) GetAnnotations() map[string]string {
	return m.Annotations
}

func (m *Connector) GetDefinition() *cschema.ConnectorDefinition {
	return m.Definition
}

// GetResource projects both lifecycle and release state like a persisted connector.
func (m *Connector) GetResource() *cschema.Connector {
	observed := cschema.ConnectorReleaseState(m.GenerationState)
	definition := cschema.ConnectorDefinition{}
	if m.Definition != nil {
		definition = *m.Definition.Clone()
	}
	return &cschema.Connector{
		TypeMeta: cschema.NewConnector().TypeMeta,
		Metadata: meta.ObjectMeta{
			ID:          m.Id.String(),
			Name:        m.Name,
			Namespace:   m.Namespace,
			Generation:  m.Generation,
			Labels:      maps.Clone(m.Labels),
			Annotations: maps.Clone(m.Annotations),
			CreatedAt:   &m.CreatedAt,
			UpdatedAt:   &m.UpdatedAt,
		},
		Spec: cschema.ConnectorSpec{
			Release:    cschema.ConnectorReleaseSpec{DesiredState: cschema.DesiredReleaseStateForObserved(observed)},
			Definition: definition,
		},
		Status: &cschema.ConnectorStatus{
			State:   cschema.ConnectorState(m.GetConnectorState()),
			Release: cschema.ConnectorReleaseStatus{State: observed},
		},
	}
}

// SetGenerationState updates only the mocked generation's release state.
func (m *Connector) SetGenerationState(_ context.Context, state database.ConnectorGenerationState) error {
	m.GenerationState = state
	return nil
}

var _ iface.Connector = (*Connector)(nil)

type ConnectorGenerationMatcher struct {
	ExpectedId         apid.ID
	ExpectedGeneration uint64
}

func (m ConnectorGenerationMatcher) Matches(x interface{}) bool {
	c, ok := x.(iface.Connector)
	if !ok {
		return false
	}

	return c.GetId() == m.ExpectedId && c.GetGeneration() == m.ExpectedGeneration
}

func (m ConnectorGenerationMatcher) String() string {
	return fmt.Sprintf("is ConnectorGeneration with ID=%s, Generation=%d", m.ExpectedId, m.ExpectedGeneration)
}
