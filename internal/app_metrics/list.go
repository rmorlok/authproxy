package app_metrics

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/hashicorp/go-multierror"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/httperr"
	"github.com/rmorlok/authproxy/internal/httpf"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

type RequestOrderByField string

const (
	RequestOrderByTimestamp           RequestOrderByField = "timestamp"
	RequestOrderByType                RequestOrderByField = "type"
	RequestOrderByCorrelationId       RequestOrderByField = "correlation_id"
	RequestOrderByConnectionId        RequestOrderByField = "connection_id"
	RequestOrderByConnectorType       RequestOrderByField = "connector_type"
	RequestOrderByConnectorId         RequestOrderByField = "connector_id"
	RequestOrderByMethod              RequestOrderByField = "method"
	RequestOrderByPath                RequestOrderByField = "path"
	RequestOrderByResponseStatusCode  RequestOrderByField = "response_status_code"
	RequestOrderByConnectorGeneration RequestOrderByField = "connector_generation"
	RequestOrderByNamespace           RequestOrderByField = "namespace"
)

var validOrderByFields = map[RequestOrderByField]bool{
	RequestOrderByTimestamp:           true,
	RequestOrderByType:                true,
	RequestOrderByCorrelationId:       true,
	RequestOrderByConnectionId:        true,
	RequestOrderByConnectorType:       true,
	RequestOrderByConnectorId:         true,
	RequestOrderByMethod:              true,
	RequestOrderByPath:                true,
	RequestOrderByResponseStatusCode:  true,
	RequestOrderByConnectorGeneration: true,
	RequestOrderByNamespace:           true,
}

func IsValidOrderByField(field RequestOrderByField) bool {
	return validOrderByFields[field]
}

type ListRequestExecutor interface {
	FetchPage(ctx context.Context) pagination.PageResult[*LogRecord]
	Enumerate(ctx context.Context, callback pagination.EnumerateCallback[*LogRecord]) error
	// OverrideLimit sets the page size for this continuation request without
	// overwriting the original limit saved in the token.
	OverrideLimit(int32)
}

type ListRequestBuilder interface {
	ListRequestExecutor
	Limit(int32) ListRequestBuilder
	OrderBy(RequestOrderByField, pagination.OrderBy) ListRequestBuilder

	/*
	 * Filters
	 */

	ForNamespaceMatcher(matcher string) ListRequestBuilder
	ForNamespaceMatchers(matchers []string) ListRequestBuilder
	ForRequestType(requestType httpf.RequestType) ListRequestBuilder
	ForCorrelationId(correlationId string) ListRequestBuilder
	ForConnectionId(u apid.ID) ListRequestBuilder
	ForConnectorType(t string) ListRequestBuilder
	ForConnectorId(u apid.ID) ListRequestBuilder
	ForConnectorGeneration(v uint64) ListRequestBuilder
	ForMethod(method string) ListRequestBuilder
	ForStatusCode(s int) ListRequestBuilder
	ForStatusCodeRangeInclusive(start, end int) ListRequestBuilder
	ForParsedStatusCodeRange(r string) (ListRequestBuilder, error)
	ForPath(path string) ListRequestBuilder
	ForPathRegex(r string) (ListRequestBuilder, error)
	ForTimestampRange(start, end time.Time) ListRequestBuilder
	ForParsedTimestampRange(r string) (ListRequestBuilder, error)
	ForLabelSelector(selector string) (ListRequestBuilder, error)
	ForResponseSource(s ResponseSource) ListRequestBuilder
	ForRateLimitId(id apid.ID) ListRequestBuilder
}

// ListFilters holds the filter, pagination, and ordering data for list requests.
// This struct is provider-agnostic and is embedded by provider-specific list builders.
type ListFilters struct {
	LimitVal        int32                `json:"limit"`
	limitOverride   int32                `json:"-"`
	Offset          int32                `json:"offset"`
	OrderByFieldVal *RequestOrderByField `json:"orderByField"`
	OrderByVal      *pagination.OrderBy  `json:"orderBy"`

	RequestType              *string           `json:"requestType,omitempty"`
	CorrelationId            *string           `json:"correlationId,omitempty"`
	ConnectionId             *apid.ID          `json:"connectionId,omitempty"`
	ConnectorType            *string           `json:"connectorType,omitempty"`
	ConnectorId              *apid.ID          `json:"connectorId,omitempty"`
	ConnectorGeneration      *uint64           `json:"connectorGeneration,omitempty"`
	Method                   *string           `json:"method,omitempty"`
	StatusCodeRangeInclusive []int             `json:"statusCodeRange,omitempty"`
	TimestampRange           []time.Time       `json:"timestampRange,omitempty"`
	Path                     *string           `json:"path,omitempty"`
	PathRegex                *string           `json:"pathRegex,omitempty"`
	NamespaceMatchers        []string          `json:"namespaceMatchers,omitempty"`
	LabelSelector            *string           `json:"labelSelector,omitempty"`
	ResponseSource           *string           `json:"responseSource,omitempty"`
	RateLimitId              *apid.ID          `json:"rateLimitId,omitempty"`
	Errors                   *multierror.Error `json:"-"`
}

func (l *ListFilters) Validate() error {
	if l.OrderByFieldVal != nil {
		if !IsValidOrderByField(*l.OrderByFieldVal) {
			msg := fmt.Sprintf("invalid order by field '%s'", *l.OrderByFieldVal)
			return httperr.BadRequest(msg, httperr.WithInternalErr(errors.New("invalid order by field")))
		}
	}

	return nil
}

func (l *ListFilters) AddError(e error) {
	l.Errors = multierror.Append(l.Errors, e)
}

func (l *ListFilters) SetLimit(limit int32) {
	l.LimitVal = limit
}

// OverrideLimit overrides the page size for this request without modifying the
// saved LimitVal encoded in subsequent continuation tokens.
func (l *ListFilters) OverrideLimit(limit int32) {
	if limit > 0 {
		l.limitOverride = limit
	}
}

// EffectiveLimit returns the active page size, falling back to LimitVal and
// finally 100 when unset.
func (l *ListFilters) EffectiveLimit() int32 {
	if l.limitOverride > 0 {
		return l.limitOverride
	}
	if l.LimitVal > 0 {
		return l.LimitVal
	}
	return 100
}

func (l *ListFilters) SetOrderBy(field RequestOrderByField, by pagination.OrderBy) {
	l.OrderByFieldVal = &field
	l.OrderByVal = &by
}

func (l *ListFilters) SetNamespaceMatcher(matcher string) error {
	if err := namespace.ValidateMatcher(matcher); err != nil {
		return err
	}
	l.NamespaceMatchers = []string{matcher}
	return nil
}

func (l *ListFilters) SetNamespaceMatchers(matchers []string) error {
	for _, matcher := range matchers {
		if err := namespace.ValidateMatcher(matcher); err != nil {
			return err
		}
	}
	l.NamespaceMatchers = matchers
	return nil
}

func (l *ListFilters) SetRequestType(requestType httpf.RequestType) {
	l.RequestType = util.ToPtr(string(requestType))
}

func (l *ListFilters) SetCorrelationId(correlationId string) {
	l.CorrelationId = util.ToPtr(correlationId)
}

func (l *ListFilters) SetConnectionId(u apid.ID) {
	l.ConnectionId = util.ToPtr(u)
}

func (l *ListFilters) SetConnectorType(t string) {
	l.ConnectorType = util.ToPtr(t)
}

func (l *ListFilters) SetConnectorId(u apid.ID) {
	l.ConnectorId = util.ToPtr(u)
}

func (l *ListFilters) SetConnectorGeneration(v uint64) {
	l.ConnectorGeneration = util.ToPtr(v)
}

func (l *ListFilters) SetMethod(method string) {
	l.Method = util.ToPtr(method)
}

func (l *ListFilters) SetStatusCode(s int) {
	l.StatusCodeRangeInclusive = []int{s, s}
}

func (l *ListFilters) SetStatusCodeRangeInclusive(start, end int) {
	l.StatusCodeRangeInclusive = []int{start, end}
}

func (l *ListFilters) SetPath(path string) {
	l.Path = util.ToPtr(path)
}

func (l *ListFilters) SetPathRegex(r string) error {
	_, err := regexp.Compile(r)
	if err != nil {
		return httperr.BadRequest(fmt.Sprintf("invalid path regex format: '%s'; cannot compile regex", r), httperr.WithInternalErr(err))
	}

	l.PathRegex = util.ToPtr(r)
	return nil
}

func (l *ListFilters) SetTimestampRange(start, end time.Time) {
	l.TimestampRange = []time.Time{start, end}
}

func (l *ListFilters) SetLabelSelector(selector string) {
	l.LabelSelector = util.ToPtr(selector)
}

func (l *ListFilters) SetResponseSource(s ResponseSource) {
	l.ResponseSource = util.ToPtr(string(s))
}

func (l *ListFilters) SetRateLimitId(id apid.ID) {
	l.RateLimitId = util.ToPtr(id)
}
