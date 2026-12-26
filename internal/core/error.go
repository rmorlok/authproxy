package core

import (
	"github.com/rmorlok/authproxy/internal/core/iface"
)

var ErrNotFound = iface.ErrNotFound
var ErrConnectionNotFound = iface.ErrConnectionNotFound
var ErrProtected = iface.ErrProtected
var ErrDraftAlreadyExists = iface.ErrDraftAlreadyExists
var ErrNotDraft = iface.ErrNotDraft
var ErrKeyDataNotConfigured = iface.ErrKeyDataNotConfigured
var ErrInvalidArgument = iface.ErrInvalidArgument
var ErrStaleContinuation = iface.ErrStaleContinuation
var ErrToolManaged = iface.ErrToolManaged
var ErrToolRevisionConflict = iface.ErrToolRevisionConflict
var ErrToolRevisionChanged = iface.ErrToolRevisionChanged
var ErrToolSetConflict = iface.ErrToolSetConflict
