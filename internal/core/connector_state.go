package core

import (
	"context"

	"github.com/rmorlok/authproxy/internal/database"
)

// SetGenerationState persists a release transition and refreshes the selected
// generation in memory only when the write succeeds.
func (c *Connector) SetGenerationState(
	ctx context.Context,
	state database.ConnectorGenerationState,
) error {
	c.l.Debug(
		"setting connector generation state",
		"current_memory_state", c.GetGenerationState(),
		"to_state", state,
	)
	err := c.s.db.SetConnectorGenerationState(
		ctx,
		c.ConnectorWithDefinition.Id,
		c.ConnectorWithDefinition.Generation,
		state,
	)
	if err == nil {
		c.ConnectorWithDefinition.GenerationState = state
	}

	return err
}
