package apply

import (
	"context"
	"net/url"

	"github.com/rmorlok/authproxy/internal/cli/apiclient"
)

// ListResourceEvents reads one page of the resource event stream with the
// configured management signer.
func (c *Client) ListResourceEvents(ctx context.Context, query url.Values) (*apiclient.ResourceEventsPage, error) {
	return c.api.ListResourceEvents(ctx, query)
}
