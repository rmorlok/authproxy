package core

import (
	"context"

	"github.com/rmorlok/authproxy/internal/database"
)

// SetState persists a new lifecycle state for the connection and updates the
// in-memory copy on success. A successful change publishes a state change for
// the connection, so subscribers such as ToolSets, whose bindings install only
// once setup completes, can react.
func (c *connection) SetState(ctx context.Context, state database.ConnectionState) error {
	c.logger.Debug(
		"setting connection state",
		"current_memory_state", c.Connection.State,
		"to_state", state,
	)

	err := c.s.db.SetConnectionState(ctx, c.Connection.Id, state)
	if err == nil {
		c.Connection.State = state

		c.s.publishChange(ctx, ResourceChange{
			Kind:       ResourceKindConnection,
			ResourceId: c.Connection.Id,
			Namespace:  c.Connection.Namespace,
			Aspects:    AspectState,
		})
	}

	return err
}
