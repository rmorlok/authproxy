package routes

import (
	"context"
	"errors"
	"net/http"

	"github.com/rmorlok/authproxy/internal/httperr"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

// continueTokenError maps a continuation-token parse error to the public API
// status code:
//   - context cancellation / deadline -> 500 (converted to 499 when canceled)
//   - pagination.ErrStaleCursor       -> 410 Gone (caller should restart list)
//   - all other parse/binding errors  -> 400 Bad Request
func continueTokenError(err error) *httperr.Error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return httperr.NewWithErr(http.StatusInternalServerError, err)
	}
	if errors.Is(err, pagination.ErrStaleCursor) {
		return httperr.Gone("continue token is stale; restart the list", httperr.WithInternalErr(err))
	}
	return httperr.BadRequest("invalid continue token", httperr.WithInternalErr(err))
}
