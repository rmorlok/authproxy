package api

import (
	"fmt"
	"strings"

	"github.com/hashicorp/go-multierror"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

// ToolSearchOrderByField identifies the ordering field for a Tool search page.
type ToolSearchOrderByField string

const (
	ToolSearchOrderByID        ToolSearchOrderByField = "id"
	ToolSearchOrderByCreatedAt ToolSearchOrderByField = "created_at"
	ToolSearchOrderByUpdatedAt ToolSearchOrderByField = "updated_at"
	ToolSearchOrderByRelevance ToolSearchOrderByField = "relevance"
)

const (
	// DefaultToolSearchLimit keeps ordinary discovery responses small. Clients
	// loading all permitted tools must follow every continuation token.
	DefaultToolSearchLimit = 5

	// MaxToolSearchLimit bounds one discovery page, not the authorized inventory.
	MaxToolSearchLimit = 100
)

// ToolSearchQuery selects one page of public usage descriptors. Selection can
// only narrow the caller's permissions; the service filters authorization before
// pagination and binds continuation tokens to the principal and catalog context.
type ToolSearchQuery struct {
	Query string `json:"query,omitempty" yaml:"query,omitempty" form:"query"`

	// LabelSelector uses the shared label syntax, parsed by the discovery
	// service. Connection selection uses apxy/cxn/-/id=<connection-id> here.
	LabelSelector string           `json:"labelSelector,omitempty" yaml:"labelSelector,omitempty" form:"labelSelector"`
	ToolSetID     string           `json:"toolSetId,omitempty" yaml:"toolSetId,omitempty" form:"toolSetId"`
	Schema        ToolSchemaDetail `json:"schema,omitempty" yaml:"schema,omitempty" form:"schema"`

	// IncludeUnavailable includes permitted tools with unavailable or unknown
	// readiness. It does not change admission or authorize execution.
	IncludeUnavailable bool `json:"includeUnavailable,omitempty" yaml:"includeUnavailable,omitempty" form:"includeUnavailable"`
	Limit              *int `json:"limit,omitempty" yaml:"limit,omitempty" form:"limit"`
	// OrderBy is a field and optional asc or desc direction. Omission lists by
	// ID ascending for a blank query or relevance descending for a text query.
	OrderBy *string `json:"orderBy,omitempty" yaml:"orderBy,omitempty" form:"orderBy"`

	// Continue is opaque. Validation does not decode or normalize its contents.
	Continue string `json:"continue,omitempty" yaml:"continue,omitempty" form:"continue"`
}

// Validate checks query shape without parsing selectors or interpreting cursors.
// An omitted schema/limit/order is valid before WithDefaults; explicit invalid values
// are rejected rather than replaced with defaults.
func (q *ToolSearchQuery) Validate() error {
	if q == nil {
		return fmt.Errorf("$: tool search query is required")
	}

	var result *multierror.Error

	if q.ToolSetID != "" {
		if err := toolsetschema.ValidateID(q.ToolSetID); err != nil {
			result = multierror.Append(result, fmt.Errorf("$.toolSetId: %w", err))
		}
	}

	switch q.Schema {
	case "", ToolSchemaDetailNone, ToolSchemaDetailCompact, ToolSchemaDetailFull:
	default:
		result = multierror.Append(result, fmt.Errorf("$.schema: must be none, compact, or full"))
	}

	if q.Limit != nil && (*q.Limit < 1 || *q.Limit > MaxToolSearchLimit) {
		result = multierror.Append(result, fmt.Errorf("$.limit: must be between 1 and %d", MaxToolSearchLimit))
	}
	if _, _, err := q.ResolveOrderBy(); err != nil {
		result = multierror.Append(result, fmt.Errorf("$.orderBy: %w", err))
	}

	return result.ErrorOrNil()
}

// ResolveOrderBy validates the requested ordering and determines its direction.
// An explicit field defaults to ascending except relevance, which defaults to
// descending and requires a nonblank search query.
func (q ToolSearchQuery) ResolveOrderBy() (ToolSearchOrderByField, pagination.OrderBy, error) {
	blankQuery := strings.TrimSpace(q.Query) == ""
	if q.OrderBy == nil {
		if blankQuery {
			return ToolSearchOrderByID, pagination.OrderByAsc, nil
		}
		return ToolSearchOrderByRelevance, pagination.OrderByDesc, nil
	}

	field, direction, err := pagination.SplitOrderByParam[ToolSearchOrderByField](*q.OrderBy)
	if err != nil {
		return "", "", err
	}
	switch field {
	case ToolSearchOrderByID,
		ToolSearchOrderByCreatedAt,
		ToolSearchOrderByUpdatedAt:
	case ToolSearchOrderByRelevance:
		if blankQuery {
			return "", "", fmt.Errorf("relevance requires a nonblank query")
		}
		if *q.OrderBy == string(field) {
			direction = pagination.OrderByDesc
		}
	default:
		return "", "", fmt.Errorf("order field must be id, created_at, updated_at, or relevance")
	}

	return field, direction, nil
}

// WithDefaults returns an independent query value with omission defaults applied.
// It detaches supplied pointers, canonicalizes valid ordering, and preserves
// selector, query, and cursor text exactly. Explicit invalid values are retained.
func (q ToolSearchQuery) WithDefaults() ToolSearchQuery {
	if q.Schema == "" {
		q.Schema = ToolSchemaDetailNone
	}

	if q.Limit == nil {
		q.Limit = util.ToPtr(DefaultToolSearchLimit)
	} else {
		q.Limit = util.CloneValue(q.Limit)
	}

	if field, direction, err := q.ResolveOrderBy(); err == nil {
		q.OrderBy = util.ToPtr(string(field) + " " + strings.ToLower(string(direction)))
	} else {
		q.OrderBy = util.CloneValue(q.OrderBy)
	}

	return q
}
