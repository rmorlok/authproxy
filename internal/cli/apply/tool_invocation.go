package apply

import (
	"context"

	"github.com/rmorlok/authproxy/internal/apid"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
)

// InvokeTool uses the shared invocation client with the configured management
// signer. It forwards the rich Tool result and execution-uncertainty errors.
func (c *Client) InvokeTool(
	ctx context.Context,
	id apid.ID,
	spec schemaapi.ToolInvokeSpec,
) (*schemaapi.ToolResult, error) {
	return c.api.InvokeTool(ctx, id, spec)
}
