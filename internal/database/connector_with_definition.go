package database

import (
	"context"
	"errors"
	"fmt"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/hashicorp/go-multierror"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

/*
 * This file deals with connector queries that combine a logical connector with
 * one of its definition generations.
 */

// ConnectorWithDefinition combines a logical connector with one of its
// generations. ConnectorState is server-owned and shared across generations.
// GenerationState describes the release of the selected definition.
type ConnectorWithDefinition struct {
	Id                     apid.ID
	Namespace              string
	Name                   scommon.ResourceName
	ConnectorState         ConnectorState
	DefinitionGenerationId apid.ID
	Generation             uint64
	GenerationState        ConnectorGenerationState
	EncryptedDefinition    encfield.EncryptedField
	Labels                 Labels
	Annotations            Annotations
	CreatedAt              time.Time
	UpdatedAt              time.Time
	DefinitionCreatedAt    time.Time
	DefinitionUpdatedAt    time.Time
	EncryptedAt            *time.Time
	DeletedAt              *time.Time
}

// connectorWithDefinitionSelectCols selects the logical connector (c) and its
// generation (dv) in scan order for direct, ranked and pinned reads.
func connectorWithDefinitionSelectCols() []string {
	return []string{
		"c.id",
		"c.namespace",
		"c.name",
		"c.state",
		"dv.id",
		"dv.generation",
		"dv.state",
		"dv.encrypted_definition",
		"c.labels",
		"c.annotations",
		"c.created_at",
		"c.updated_at",
		"dv.created_at",
		"dv.updated_at",
		"dv.encrypted_at",
		"c.deleted_at",
	}
}

// fields matches the column order of connectorWithDefinitionSelectCols.
func (cv *ConnectorWithDefinition) fields() []any {
	return []any{
		&cv.Id,
		&cv.Namespace,
		&cv.Name,
		&cv.ConnectorState,
		&cv.DefinitionGenerationId,
		&cv.Generation,
		&cv.GenerationState,
		&cv.EncryptedDefinition,
		&cv.Labels,
		&cv.Annotations,
		&cv.CreatedAt,
		&cv.UpdatedAt,
		&cv.DefinitionCreatedAt,
		&cv.DefinitionUpdatedAt,
		&cv.EncryptedAt,
		&cv.DeletedAt,
	}
}

// definitionGeneration projects only fields owned by this generation.
func (cv *ConnectorWithDefinition) definitionGeneration() ConnectorGeneration {
	return ConnectorGeneration{
		Id:                  cv.DefinitionGenerationId,
		ConnectorId:         cv.Id,
		Generation:          cv.Generation,
		State:               cv.GenerationState,
		EncryptedDefinition: cv.EncryptedDefinition,
		CreatedAt:           cv.DefinitionCreatedAt,
		UpdatedAt:           cv.DefinitionUpdatedAt,
		EncryptedAt:         cv.EncryptedAt,
	}
}

func (cv *ConnectorWithDefinition) GetId() apid.ID {
	return cv.Id
}

func (cv *ConnectorWithDefinition) GetNamespace() string {
	return cv.Namespace
}

func (cv *ConnectorWithDefinition) GetGeneration() uint64 {
	return cv.Generation
}

func (cv *ConnectorWithDefinition) Validate() error {
	result := &multierror.Error{}

	if cv.Id.IsNil() {
		result = multierror.Append(result, errors.New("connector id is required"))
	}
	if err := cv.Id.ValidatePrefix(apid.PrefixConnector); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connector id: %w", err))
	}
	if err := namespace.ValidatePath(cv.Namespace); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connector namespace: %w", err))
	}
	if cv.Name != "" {
		if err := cv.Name.Validate(); err != nil {
			result = multierror.Append(result, fmt.Errorf("invalid connector name: %w", err))
		}
	}
	if err := cv.Labels.Validate(); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connector labels: %w", err))
	}
	if err := cv.Annotations.Validate(); err != nil {
		result = multierror.Append(result, fmt.Errorf("invalid connector annotations: %w", err))
	}

	definitionGeneration := cv.definitionGeneration()
	if definitionGeneration.Id.IsNil() {
		definitionGeneration.Id = apid.New(apid.PrefixConnectorGeneration)
	}
	if err := definitionGeneration.Validate(); err != nil {
		result = multierror.Append(result, err)
	}

	return result.ErrorOrNil()
}

type ConnectorOrderByField string

const (
	ConnectorOrderById         ConnectorOrderByField = "id"
	ConnectorOrderByGeneration ConnectorOrderByField = "generation"
	ConnectorOrderByNamespace  ConnectorOrderByField = "namespace"
	ConnectorOrderByState      ConnectorOrderByField = "state"
	ConnectorOrderByCreatedAt  ConnectorOrderByField = "created_at"
	ConnectorOrderByUpdatedAt  ConnectorOrderByField = "updated_at"
	ConnectorOrderByType       ConnectorOrderByField = "type"
)

func IsValidConnectorOrderByField[T string | ConnectorOrderByField](field T) bool {
	switch ConnectorOrderByField(field) {
	case ConnectorOrderById,
		ConnectorOrderByGeneration,
		ConnectorOrderByNamespace,
		ConnectorOrderByState,
		ConnectorOrderByCreatedAt,
		ConnectorOrderByUpdatedAt,
		ConnectorOrderByType:
		return true
	default:
		return false
	}
}

type ListConnectorsExecutor interface {
	FetchPage(context.Context) pagination.PageResult[ConnectorWithDefinition]
	Enumerate(context.Context, pagination.EnumerateCallback[ConnectorWithDefinition]) error
	// OverrideLimit sets the page size for this continuation request without
	// overwriting the original limit saved in the token.
	OverrideLimit(int32)
}

type ListConnectorsBuilder interface {
	ListConnectorsExecutor
	Limit(int32) ListConnectorsBuilder
	// ResumeAfter pages in key order (connector id), continuing after a position taken
	// from PageResult.Position; an empty position starts at the beginning. It cannot be
	// combined with OrderBy.
	ResumeAfter(position string) ListConnectorsBuilder
	ForType(string) ListConnectorsBuilder
	ForId(apid.ID) ListConnectorsBuilder
	ForNamespaceMatcher(string) ListConnectorsBuilder
	ForNamespaceMatchers([]string) ListConnectorsBuilder
	ForName(name scommon.ResourceName) ListConnectorsBuilder
	ForConnectorState(ConnectorState) ListConnectorsBuilder
	// ForState and ForStates filter the selected generation's release state.
	ForState(ConnectorGenerationState) ListConnectorsBuilder
	ForStates([]ConnectorGenerationState) ListConnectorsBuilder
	OrderBy(ConnectorOrderByField, pagination.OrderBy) ListConnectorsBuilder
	IncludeDeleted() ListConnectorsBuilder
	ForLabelSelector(selector string) ListConnectorsBuilder
}

// listConnectorsFilters is the state of a connector listing: its filters and its
// paging. It is serialized into encrypted cursors, so field JSON names are part of the
// cursor format.
type listConnectorsFilters struct {
	s                 *service                   `json:"-"`
	ConnectorStateVal *ConnectorState            `json:"connectorState,omitempty"`
	StatesVal         []ConnectorGenerationState `json:"states,omitempty"`
	NamespaceMatchers []string                   `json:"namespaceMatchers,omitempty"`
	TypeVal           []string                   `json:"types,omitempty"`
	IdsVal            []apid.ID                  `json:"ids,omitempty"`
	NameVal           *scommon.ResourceName      `json:"name,omitempty"`
	IncludeDeletedVal bool                       `json:"includeDeleted,omitempty"`
	LabelSelectorVal  *string                    `json:"labelSelector,omitempty"`
	Errors            *multierror.Error          `json:"-"`

	// listPaging owns the page size, order and position. See listPaging.
	listPaging[ConnectorOrderByField]
}

func (l *listConnectorsFilters) addError(e error) ListConnectorsBuilder {
	l.Errors = multierror.Append(l.Errors, e)
	return l
}

func (l *listConnectorsFilters) Limit(limit int32) ListConnectorsBuilder {
	l.listPaging.setLimit(limit)
	return l
}

func (l *listConnectorsFilters) OverrideLimit(limit int32) {
	l.listPaging.overrideLimit(limit)
}

// ResumeAfter selects key order by connector id, continuing after position.
func (l *listConnectorsFilters) ResumeAfter(position string) ListConnectorsBuilder {
	l.listPaging.resumeAfter(position)
	return l
}

// ForConnectorState filters by logical lifecycle without changing which
// generation represents each connector.
func (l *listConnectorsFilters) ForConnectorState(state ConnectorState) ListConnectorsBuilder {
	l.ConnectorStateVal = &state
	return l
}

func (l *listConnectorsFilters) ForState(state ConnectorGenerationState) ListConnectorsBuilder {
	l.StatesVal = []ConnectorGenerationState{state}
	return l
}

func (l *listConnectorsFilters) ForStates(states []ConnectorGenerationState) ListConnectorsBuilder {
	l.StatesVal = states
	return l
}

func (l *listConnectorsFilters) ForNamespaceMatcher(matcher string) ListConnectorsBuilder {
	if err := namespace.ValidateMatcher(matcher); err != nil {
		return l.addError(err)
	} else {
		l.NamespaceMatchers = []string{matcher}
	}

	return l
}

func (l *listConnectorsFilters) ForNamespaceMatchers(matchers []string) ListConnectorsBuilder {
	for _, matcher := range matchers {
		if err := namespace.ValidateMatcher(matcher); err != nil {
			return l.addError(err)
		}
	}
	l.NamespaceMatchers = matchers
	return l
}

func (l *listConnectorsFilters) ForType(t string) ListConnectorsBuilder {
	l.TypeVal = []string{t}
	return l
}

func (l *listConnectorsFilters) ForId(id apid.ID) ListConnectorsBuilder {
	l.IdsVal = []apid.ID{id}
	return l
}

func (l *listConnectorsFilters) ForName(name scommon.ResourceName) ListConnectorsBuilder {
	if err := name.Validate(); err != nil {
		return l.addError(err)
	}
	l.NameVal = &name
	return l
}

func (l *listConnectorsFilters) OrderBy(field ConnectorOrderByField, by pagination.OrderBy) ListConnectorsBuilder {
	if IsValidConnectorOrderByField(field) {
		l.listPaging.setOrder(field, by)
	}
	return l
}

func (l *listConnectorsFilters) IncludeDeleted() ListConnectorsBuilder {
	l.IncludeDeletedVal = true
	return l
}

func (l *listConnectorsFilters) ForLabelSelector(selector string) ListConnectorsBuilder {
	l.LabelSelectorVal = &selector
	return l
}

func (l *listConnectorsFilters) FromCursor(ctx context.Context, cursor string) (ListConnectorsExecutor, error) {
	s := l.s
	parsed, err := pagination.ParseCursor[listConnectorsFilters](ctx, s.cursorEncryptor, cursor)

	if err != nil {
		return nil, err
	}

	*l = *parsed
	l.s = s

	return l, nil
}

// orderClauses maps a caller-chosen order field to ORDER BY clauses over the
// connector listing's query, where c is the connector and dv its displayed generation.
func (l *listConnectorsFilters) orderClauses(field ConnectorOrderByField, direction string) []string {
	orderCol := string(field)
	switch field {
	case ConnectorOrderByGeneration, ConnectorOrderByState:
		orderCol = "dv." + orderCol
	case ConnectorOrderByType:
		orderCol = "json_extract(c.labels, '$.type')"
		if l.s.cfg.GetProvider() == sconfig.DatabaseProviderPostgres {
			orderCol = "c.labels ->> 'type'"
		}
	default:
		orderCol = "c." + orderCol
	}
	clauses := []string{fmt.Sprintf("%s %s", orderCol, direction)}
	// Connector id breaks ties, in the same direction, so the order is total.
	if field != ConnectorOrderById {
		clauses = append(clauses, fmt.Sprintf("c.id %s", direction))
	}
	return clauses
}

// fetchPage runs one page of the listing and advances its paging past the returned
// rows. Key-ordered pages report the last connector id as PageResult.Position.
func (l *listConnectorsFilters) fetchPage(ctx context.Context) pagination.PageResult[ConnectorWithDefinition] {
	if err := l.Errors.ErrorOrNil(); err != nil {
		return pagination.PageResult[ConnectorWithDefinition]{Error: err}
	}

	if err := l.listPaging.validate(); err != nil {
		return pagination.PageResult[ConnectorWithDefinition]{Error: err}
	}

	// Choose the displayed generation by release state independently of
	// the connector lifecycle. Apply both filters after ranking.
	rankedRowsCTE := fmt.Sprintf(`
        SELECT
            *,
            ROW_NUMBER() OVER (
                PARTITION BY connector_id
                ORDER BY
                    CASE state
                        WHEN 'primary' THEN 1
                        WHEN 'draft' THEN 2
                        WHEN 'active' THEN 3
                        WHEN 'archived' THEN 4
                        ELSE 5
                    END,
                    generation DESC
            ) AS row_num
        FROM %s
    `, ConnectorGenerationsTable)

	q := l.s.sq.Select(connectorWithDefinitionSelectCols()...).
		With("ranked_rows", sq.Expr(rankedRowsCTE)).
		From(ConnectorsTable+" c").
		Join("ranked_rows dv ON dv.connector_id = c.id").
		Where("dv.row_num = ?", 1)

	if len(l.TypeVal) > 0 {
		typeExpr := "json_extract(c.labels, '$.type')"
		if l.s.cfg.GetProvider() == sconfig.DatabaseProviderPostgres {
			typeExpr = "c.labels ->> 'type'"
		}
		q = q.Where(sq.Eq{typeExpr: l.TypeVal})
	}

	if len(l.IdsVal) > 0 {
		q = q.Where(sq.Eq{"c.id": l.IdsVal})
	}

	if l.NameVal != nil {
		q = q.Where(sq.Eq{"c.name": *l.NameVal})
	}

	if l.ConnectorStateVal != nil {
		q = q.Where(sq.Eq{"c.state": *l.ConnectorStateVal})
	}

	if len(l.StatesVal) > 0 {
		q = q.Where(sq.Eq{"dv.state": l.StatesVal})
	}

	if len(l.NamespaceMatchers) > 0 {
		q = restrictToNamespaceMatchers(q, "c.namespace", l.NamespaceMatchers)
	}

	if l.LabelSelectorVal != nil {
		selector, err := ParseLabelSelector(*l.LabelSelectorVal)
		if err != nil {
			return pagination.PageResult[ConnectorWithDefinition]{Error: err}
		}

		q = selector.ApplyToSqlBuilderWithProvider(q, "c.labels", l.s.cfg.GetProvider())
	}

	if !l.IncludeDeletedVal {
		q = q.Where(sq.Eq{"c.deleted_at": nil})
	}

	// The key is the connector id: one row per connector, and it never changes. With no
	// order chosen, connectors are listed by id.
	q = l.listPaging.applyOrdered(q, "c.id", l.orderClauses)

	sqlStr, sqlArgs, sqlErr := q.ToSql()
	rows, err := q.RunWith(l.s.db).Query()

	if err != nil {
		if sqlErr == nil {
			l.s.logger.Error("list connectors query failed", "sql", sqlStr, "args", sqlArgs, "error", err)
		} else {
			l.s.logger.Error("list connectors query failed", "error", err, "sql_error", sqlErr)
		}
		return pagination.PageResult[ConnectorWithDefinition]{Error: err}
	}
	defer rows.Close()

	var connectors []ConnectorWithDefinition
	for rows.Next() {
		var c ConnectorWithDefinition
		err := rows.Scan(c.fields()...)
		if err != nil {
			return pagination.PageResult[ConnectorWithDefinition]{Error: err}
		}

		connectors = append(connectors, c)
	}
	if err := rows.Err(); err != nil {
		return pagination.PageResult[ConnectorWithDefinition]{Error: err}
	}

	page, hasMore, position := nextPage(&l.listPaging, connectors, func(c ConnectorWithDefinition) string { return string(c.Id) })

	cursor := ""
	if hasMore {
		cursor, err = pagination.MakeCursor(ctx, l.s.cursorEncryptor, l)
		if err != nil {
			return pagination.PageResult[ConnectorWithDefinition]{Error: err}
		}
	}

	return pagination.PageResult[ConnectorWithDefinition]{
		HasMore:  hasMore,
		Results:  page,
		Cursor:   cursor,
		Position: position,
	}
}

func (l *listConnectorsFilters) FetchPage(ctx context.Context) pagination.PageResult[ConnectorWithDefinition] {
	return l.fetchPage(ctx)
}

// Enumerate walks every page, calling callback for each. Unless the caller chose an
// order or continued from an offset cursor, it walks in connector id order, so writes
// made during the walk do not make it skip or repeat connectors.
func (l *listConnectorsFilters) Enumerate(ctx context.Context, callback pagination.EnumerateCallback[ConnectorWithDefinition]) error {
	l.listPaging.startEnumerate()

	var err error
	keepGoing := pagination.Continue
	hasMore := true

	for err == nil && hasMore && bool(keepGoing) {
		result := l.FetchPage(ctx)
		hasMore = result.HasMore

		if result.Error != nil {
			return result.Error
		}
		keepGoing, err = callback(result)
	}

	return err
}

func (s *service) ListConnectorsBuilder() ListConnectorsBuilder {
	return &listConnectorsFilters{
		s: s,
	}
}

func (s *service) ListConnectorsFromCursor(ctx context.Context, cursor string) (ListConnectorsExecutor, error) {
	b := &listConnectorsFilters{
		s: s,
	}

	return b.FromCursor(ctx, cursor)
}
