package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/schema/resources/namespace"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

// MaxToolCandidateLimit bounds one internal scan, independently of a public
// discovery page. Authorization may discard any or all candidates in a scan.
const MaxToolCandidateLimit = 100

// ToolCandidateQuery narrows an internal traversal of current Tool projections.
// It is not a public search request or permission check. All filters intersect,
// except that namespace matchers and verb aliases each match any member.
type ToolCandidateQuery struct {
	// NamespaceMatchers is an explicit scan scope. Nil or empty matches nothing.
	NamespaceMatchers []string `json:"namespaceMatchers"`

	// LabelSelector matches Tool labels, including inherited connection identity.
	LabelSelector string `json:"labelSelector"`

	// ToolSetId selects Tools actually owned by this logical ToolSet through
	// their installed binding. Nil omits the filter.
	ToolSetId apid.ID `json:"toolSetId,omitempty"`

	// AnyVerbs matches exact literal aliases, never permission wildcard patterns.
	// Nil omits this prefilter; a nonnil empty slice matches nothing. The caller
	// must still check actor/JWT permission intersection for the same Tool alias.
	// Preserve nil versus empty when serializing a continuation cursor.
	AnyVerbs []string `json:"anyVerbs"`

	// Limit must be between one and MaxToolCandidateLimit; there is no default.
	Limit int `json:"limit"`
}

// toolCandidateCursor preserves the original query and exclusive scan position
// inside the shared encrypted cursor format. Embedding the query keeps cursor
// filters in sync with the initial request without exposing the position to callers.
type toolCandidateCursor struct {
	ToolCandidateQuery
	AfterID apid.ID `json:"afterId"`
}

// ToolCandidate contains current metadata needed for later authorization and
// discovery preparation. Only the bounded keywords annotation is read from
// annotations. No executable source, schemas, resolved configuration, or
// credentials are read. It is not a public descriptor.
type ToolCandidate struct {
	Id             apid.ID
	Namespace      string
	Name           common.ResourceName
	ConnectionId   apid.ID
	ConnectionName common.ResourceName
	// ConnectionState and the Connector pin capture the current connection
	// context for discovery. The pin is independent of the connector's primary.
	ConnectionState     ConnectionState
	ConnectorId         apid.ID
	ConnectorGeneration uint64
	ActiveRevision      uint64
	// CreatedAt identifies when this logical Tool was created. UpdatedAt also
	// reflects metadata changes that need not advance its active revision.
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Description string
	Verbs       []string
	Labels      Labels
	// ToolSetId is the logical owner from the installed binding, or nil for a
	// standalone Tool. It never comes from authored or inherited labels.
	ToolSetId apid.ID
	// SourceGeneration is the Tool revision's installed source generation, or
	// nil for a standalone Tool. Publishing a new ToolSet does not change it.
	SourceGeneration *uint64
	// Keywords is the bounded plain-text search annotation owned by this Tool.
	// An absent, oversized, invalid, or non-string value contributes no text.
	Keywords string
	// ConnectionLabels is the current connection row's own label snapshot,
	// rather than the Tool's potentially lagging inherited label projection.
	ConnectionLabels Labels
}

// ToolCandidatePage is a bounded internal batch, not an authorized result page.
// Callers must keep scanning after rejected candidates, filter permissions before
// visible ranking/counts/pagination, and bind public cursors to principal, JWT
// scope, and query. Calls do not share a snapshot: inserts before the scan position
// are not revisited, and invocation must recheck the current Tool and parents.
type ToolCandidatePage struct {
	Items []ToolCandidate
	// Cursor resumes through ListToolCandidatesFromCursor with the same filters
	// and limit. It is empty at the end. The opaque cursor preserves a position
	// in the producing database's ID order; it does not confer authorization.
	Cursor string
}

// validate checks all supplied filters, including when an empty scope would
// return no rows. It parses the shared label syntax once for query construction.
func (q ToolCandidateQuery) validate() (LabelSelector, error) {
	if q.Limit < 1 || q.Limit > MaxToolCandidateLimit {
		return nil, fmt.Errorf("tool candidate limit must be between 1 and %d", MaxToolCandidateLimit)
	}
	if !q.ToolSetId.IsNil() {
		if err := validateToolSetID(q.ToolSetId); err != nil {
			return nil, err
		}
	}

	for _, matcher := range q.NamespaceMatchers {
		if err := namespace.ValidateMatcher(matcher); err != nil {
			return nil, fmt.Errorf("invalid tool candidate namespace matcher: %w", err)
		}
	}

	for _, verb := range q.AnyVerbs {
		if strings.TrimSpace(verb) == "" || strings.TrimSpace(verb) != verb {
			return nil, errors.New("tool candidate verbs must be nonempty without surrounding whitespace")
		}
	}

	return ParseLabelSelector(q.LabelSelector)
}

// ListToolCandidates starts an ID-ordered traversal using only current metadata.
// Tools, their namespaces, connections, and active revisions must be live and
// agree on the binding. Missing legacy projections are excluded until prepared.
// Connection setup, authentication, and probe state do not filter this scan:
// later policy determines readiness and whether unavailable descriptors appear.
// Generated Tools require a live installed binding and a matching published
// source generation; selector changes take effect through reconciliation.
func (s *service) ListToolCandidates(
	ctx context.Context,
	params ToolCandidateQuery,
) (ToolCandidatePage, error) {
	return s.listToolCandidates(ctx, params, apid.Nil)
}

// ListToolCandidatesFromCursor resumes a candidate traversal with its saved
// filters, limit, and position. Invalid cursors return an error without querying
// candidates. The cursor protects scan state but does not authorize its results.
func (s *service) ListToolCandidatesFromCursor(
	ctx context.Context,
	cursor string,
) (ToolCandidatePage, error) {
	parsed, err := pagination.ParseCursor[toolCandidateCursor](ctx, s.cursorEncryptor, cursor)
	if err != nil {
		return ToolCandidatePage{}, err
	}

	// Every continuation follows a returned Tool. Requiring its ID also rejects
	// unrelated list cursors that lack this traversal's position.
	if err := validateToolID(parsed.AfterID); err != nil {
		return ToolCandidatePage{}, err
	}

	return s.listToolCandidates(ctx, parsed.ToolCandidateQuery, parsed.AfterID)
}

// listToolCandidates validates the query and reads a bounded batch after the
// supplied position. A lookahead row produces a cursor containing the original
// query and last returned ID, so callers do not need to retain either themselves.
func (s *service) listToolCandidates(
	ctx context.Context,
	params ToolCandidateQuery,
	afterID apid.ID,
) (ToolCandidatePage, error) {
	selector, err := params.validate()
	if err != nil {
		return ToolCandidatePage{}, err
	}

	if err := ctx.Err(); err != nil {
		return ToolCandidatePage{}, err
	}
	page := ToolCandidatePage{
		Items: []ToolCandidate{},
	}

	if len(params.NamespaceMatchers) == 0 ||
		(params.AnyVerbs != nil && len(params.AnyVerbs) == 0) {
		return page, nil
	}

	q := s.sq.Select(
		"t.id",
		"t.namespace",
		"t.name",
		"t.connection_id",
		"c.name",
		"c.state",
		"c.connector_id",
		"c.connector_generation",
		"t.active_revision",
		"t.created_at",
		"t.updated_at",
		"t.description",
		"t.verbs",
		"t.labels",
		"c.labels",
		"source_binding.tool_set_id",
		"r.source_generation",
	).
		Column(s.boundedToolAnnotationColumn(toolschema.SearchKeywordsAnnotation, toolschema.MaxSearchKeywordsBytes)).
		From(ToolsTable + " t").
		Join(NamespacesTable + " n ON n.path = t.namespace").
		Join(ConnectionsTable + " c ON c.id = t.connection_id AND c.namespace = t.namespace").
		Join(ToolRevisionsTable + " r ON r.tool_id = t.id AND r.revision = t.active_revision AND r.connection_id = t.connection_id").
		LeftJoin(ToolSetBindingsTable + " source_binding ON source_binding.id = t.binding_id").
		Where(sq.Eq{
			"t.deleted_at": nil,
			"n.deleted_at": nil,
			"c.deleted_at": nil,
			"r.deleted_at": nil,
		}).
		Where(s.currentToolOwnershipCondition()).
		Where(sq.NotEq{"t.description": ""}).
		OrderBy("t.id ASC").
		Limit(uint64(params.Limit + 1))

	// Namespace paths are ASCII. A literal prefix comparison preserves case and
	// underscores on both providers, unlike LIKE's wildcard/case behavior.
	var scopes sq.Or
	for _, matcher := range params.NamespaceMatchers {
		base := strings.TrimSuffix(matcher, namespace.WildcardSuffix)
		condition := sq.Or{sq.Eq{"t.namespace": base}}

		if base != matcher {
			prefix := base + namespace.PathSeparator
			condition = append(condition, sq.Expr("substr(t.namespace, 1, ?) = ?", len(prefix), prefix))
		}

		scopes = append(scopes, condition)
	}

	q = selector.ApplyToSqlBuilderWithProvider(
		q.Where(scopes),
		"t.labels",
		s.cfg.GetProvider(),
	)
	if !params.ToolSetId.IsNil() {
		q = q.Where(sq.Eq{"source_binding.tool_set_id": params.ToolSetId})
	}

	if !afterID.IsNil() {
		q = q.Where(sq.Gt{"t.id": afterID})
	}

	iterator := "json_each(t.verbs) AS tool_verb"
	if s.cfg.GetProvider() == config.DatabaseProviderPostgres {
		iterator = "jsonb_array_elements_text(t.verbs) AS tool_verb(value)"
	}

	// Keep placeholders relative until the outer query numbers all parameters.
	// EXISTS also excludes NULL/empty legacy verb lists without duplicating a
	// Tool when multiple aliases match the filter.
	verbs := s.sq.
		Select("1").
		From(iterator).
		PlaceholderFormat(sq.Question)
	if params.AnyVerbs != nil {
		verbs = verbs.Where(sq.Eq{"tool_verb.value": params.AnyVerbs})
	}
	q = q.Where(sq.Expr("EXISTS (?)", verbs))

	rows, err := q.
		RunWith(s.db).
		QueryContext(ctx)
	if err != nil {
		return ToolCandidatePage{}, err
	}
	defer rows.Close()

	for rows.Next() {
		var item ToolCandidate
		if err := rows.Scan(
			&item.Id,
			&item.Namespace,
			&item.Name,
			&item.ConnectionId,
			&item.ConnectionName,
			&item.ConnectionState,
			&item.ConnectorId,
			&item.ConnectorGeneration,
			&item.ActiveRevision,
			&item.CreatedAt,
			&item.UpdatedAt,
			&item.Description,
			(*toolVerbsDB)(&item.Verbs),
			&item.Labels,
			&item.ConnectionLabels,
			&item.ToolSetId,
			&item.SourceGeneration,
			&item.Keywords,
		); err != nil {
			return ToolCandidatePage{}, err
		}
		item.Keywords = toolschema.BoundedSearchKeywords(item.Keywords)

		page.Items = append(page.Items, item)
	}

	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return ToolCandidatePage{}, err
	}

	if len(page.Items) > params.Limit {
		page.Items = page.Items[:params.Limit]
		page.Cursor, err = pagination.MakeCursor(
			ctx,
			s.cursorEncryptor,
			toolCandidateCursor{
				ToolCandidateQuery: params,
				AfterID:            page.Items[len(page.Items)-1].Id,
			},
		)
		if err != nil {
			return ToolCandidatePage{}, err
		}
	}

	return page, nil
}

// boundedToolAnnotationColumn selects a string annotation from the Tool row
// aliased as t. Missing, non-string, and oversized values contribute an empty
// string so callers never transfer the full annotation map or oversized text.
func (s *service) boundedToolAnnotationColumn(key string, maxBytes int) sq.Sqlizer {
	if s.cfg.GetProvider() == config.DatabaseProviderPostgres {
		return sq.Expr(`CASE WHEN jsonb_typeof(t.annotations -> CAST(? AS text)) = 'string'
			AND octet_length(t.annotations ->> CAST(? AS text)) <= ?
			THEN t.annotations ->> CAST(? AS text) ELSE '' END`, key, key, maxBytes, key)
	}
	path := `$."` + key + `"`
	return sq.Expr(`CASE WHEN json_type(t.annotations, ?) = 'text'
		AND length(CAST(json_extract(t.annotations, ?) AS BLOB)) <= ?
		THEN json_extract(t.annotations, ?) ELSE '' END`, path, path, maxBytes, path)
}
