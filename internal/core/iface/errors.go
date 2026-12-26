package iface

import (
	"errors"
	"fmt"

	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

var ErrNotFound = database.ErrNotFound
var ErrConnectionNotFound = fmt.Errorf("connection not found: %w", ErrNotFound)
var ErrProtected = database.ErrProtected
var ErrDraftAlreadyExists = errors.New("a draft generation already exists")
var ErrNotDraft = errors.New("generation is not a draft")
var ErrKeyDataNotConfigured = errors.New("key data is not configured")

// ErrInvalidArgument signals that the caller supplied input the core
// service can't operate on (missing required field, malformed value,
// etc.). Higher layers wrap it into the appropriate HTTP 400.
var ErrInvalidArgument = errors.New("invalid argument")

// ErrStaleContinuation signals that an authentic continuation token is no
// longer valid because caller permissions or the visible catalog changed.
// Higher layers wrap it into HTTP 410 Gone so callers know to restart the list.
var ErrStaleContinuation = pagination.ErrStaleCursor
