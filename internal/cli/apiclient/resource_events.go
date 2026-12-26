package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
)

// ErrInvalidResourceEventsResponse identifies a successful response that isn't
// a usable page of the resource event stream.
var ErrInvalidResourceEventsResponse = errors.New("invalid resource events response")

// ResourceEventsPage is one page of the resource event stream.
type ResourceEventsPage struct {
	// Metadata has the position to resume from. Its Continue is never empty.
	Metadata schemaapi.ResourceEventListMetaJson `json:"metadata"`

	// Items are the events as the server sent them, so a consumer that passes
	// them on keeps fields this version of the client doesn't know.
	Items []json.RawMessage `json:"items"`
}

// ListResourceEvents reads one page of the resource event stream. query holds
// the endpoint's parameters. A position that is no longer retained returns an
// APIError with status 410. The request is never retried, but it only reads, so
// callers can repeat it.
func (c *Client) ListResourceEvents(ctx context.Context, query url.Values) (*ResourceEventsPage, error) {
	data, _, err := c.Request(ctx, http.MethodGet, "resource-events", query, nil)
	if err != nil {
		return nil, err
	}

	// Without a position, the next request would start the stream again, so such
	// a page is rejected rather than passed on.
	var page ResourceEventsPage
	if err := json.Unmarshal(data, &page); err != nil || page.Metadata.Continue == "" {
		return nil, ErrInvalidResourceEventsResponse
	}

	return &page, nil
}
