package core

import (
	"context"

	"github.com/rmorlok/authproxy/internal/database"
)

// SetState persists a new lifecycle state for the connection and updates the
// in-memory copy on success. The database records the state change in the
// resource change outbox, from which the relay delivers it to subscribers such
// as ToolSets, whose bindings install only once setup completes.
func (c *connection) SetState(ctx context.Context, state database.ConnectionState) error {
	c.logger.Debug(
		"setting connection state",
		"current_memory_state", c.Connection.State,
		"to_state", state,
	)

	err := c.s.db.SetConnectionState(ctx, c.Connection.Id, state)
	if err == nil {
		c.Connection.State = state

	}

	return err
}
