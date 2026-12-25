package routes

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core"
	coreiface "github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	schemaapiopenapi "github.com/rmorlok/authproxy/internal/schema/api/openapi"
	"github.com/rmorlok/authproxy/internal/schema/common"
)

var _ = schemaapiopenapi.ToolDescriptorJson{}
var _ = schemaapiopenapi.ListToolDescriptorsResponseJson{}

// AgentToolsRoutes exposes Tool usage metadata and minimal connection
// identities gated by the caller's effective Tool and proxy grants.
type AgentToolsRoutes struct {
	auth auth.A
	core coreiface.C
}

// NewAgentToolsRoutes prepares the agent-facing Tool discovery routes.
func NewAgentToolsRoutes(authService auth.A, c coreiface.C) *AgentToolsRoutes {
	return &AgentToolsRoutes{
		auth: authService,
		core: c,
	}
}

// Register mounts agent discovery under the API version. Responses are scoped
// to the caller's effective grants, so neither success nor denial is cacheable.
func (r *AgentToolsRoutes) Register(g gin.IRouter) {
	group := g.Group("/agent", func(gctx *gin.Context) {
		gctx.Header("Cache-Control", "private, no-store")
		gctx.Next()
	}, r.auth.Required())
	group.GET("/tools", r.search)
	group.GET("/tools/:id", r.describe)
	group.GET("/connections", r.listConnections)
}

// search returns a page of usage descriptors authorized by each Tool's verbs.
//
// @Summary     Search permitted Tools
// @Description List or search permitted Tool usage descriptors. Only ready Tools are included by default. Repeat the search options with the opaque continuation to obtain the next page; limit may be overridden per request or omitted to reuse the original limit.
// @Tags        agent
// @Produce     json
// @Param       query              query string false "Search words across Tool names, descriptions, keywords, and labels"
// @Param       labelSelector      query string false "Tool label selector"
// @Param       toolSetId          query string false "Installed ToolSet ID"
// @Param       schema             query string false "Schema detail" Enums(none,compact,full) default(none)
// @Param       includeUnavailable query bool   false "Include permitted unavailable Tools" default(false)
// @Param       orderBy            query string false "Order by id, created_at, updated_at, or relevance, optionally followed by asc or desc. Defaults to id asc without query or relevance desc with query. Relevance requires query."
// @Param       limit              query int    false "Page size" minimum(1) maximum(100) default(5)
// @Param       continue           query string false "Opaque continuation from the preceding page"
// @Success     200 {object} schemaapiopenapi.ListToolDescriptorsResponseJson
// @Failure     400 {object} ErrorResponse
// @Failure     401 {object} ErrorResponse
// @Failure     403 {object} ErrorResponse
// @Failure     410 {object} ErrorResponse
// @Failure     500 {object} ErrorResponse
// @Security    BearerAuth
// @Router      /agent/tools [get]
func (r *AgentToolsRoutes) search(gctx *gin.Context) {
	query, err := bindAgentToolSearchQuery(gctx)
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.BadRequestErr(err, httperr.WithPublicErr(err)))
		return
	}

	// Each Tool declares its own permission verbs. The search service checks
	// those grants on the actual bound connection before ranking and projection.
	page, err := r.core.SearchTools(
		gctx.Request.Context(),
		auth.MustGetAuthFromGinContext(gctx),
		query,
	)
	if err != nil {
		switch {
		case errors.Is(err, core.ErrStaleContinuation):
			apgin.WriteError(gctx, nil, httperr.Gone("continue token is stale; restart the search", httperr.WithInternalErr(err)))
		case errors.Is(err, core.ErrInvalidArgument):
			apgin.WriteError(gctx, nil, httperr.BadRequestErr(err, httperr.WithPublicErr(err)))
		default:
			apgin.WriteError(gctx, nil, httperr.InternalServerError(httperr.WithInternalErr(err)))
		}
		return
	}
	if err := page.Validate(); err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerError(httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, page)
}

// bindAgentToolSearchQuery rejects ambiguous scalar occurrences before Gin
// binds the canonical query DTO. Typed options must have an explicit value
// when supplied, while empty text filters and continuation mean omission.
func bindAgentToolSearchQuery(gctx *gin.Context) (schemaapi.ToolSearchQuery, error) {
	var query schemaapi.ToolSearchQuery

	values, err := url.ParseQuery(gctx.Request.URL.RawQuery)
	if err != nil {
		return query, errors.New("invalid tool search query encoding")
	}

	for _, key := range []string{
		"query",
		"labelSelector",
		"toolSetId",
		"schema",
		"includeUnavailable",
		"orderBy",
		"limit",
		"continue",
	} {
		if len(values[key]) > 1 {
			return query, fmt.Errorf("%s must be specified at most once", key)
		}
	}

	for _, key := range []string{"schema", "includeUnavailable", "orderBy", "limit"} {
		if values.Has(key) && values.Get(key) == "" {
			return query, fmt.Errorf("%s requires a value", key)
		}
	}

	if err := gctx.ShouldBindQuery(&query); err != nil {
		return query, err
	}

	return query, nil
}

// describe returns the usage descriptor for one permitted Tool.
//
// @Summary     Describe a permitted Tool
// @Description Return one Tool's authorized usage descriptor. Denied and missing Tools both return 404.
// @Tags        agent
// @Produce     json
// @Param       id      path  string true  "Tool ID"
// @Param       schema  query string false "Schema detail" Enums(none,compact,full) default(full)
// @Success     200 {object} schemaapiopenapi.ToolDescriptorJson
// @Failure     400 {object} ErrorResponse
// @Failure     401 {object} ErrorResponse
// @Failure     403 {object} ErrorResponse
// @Failure     404 {object} ErrorResponse
// @Failure     500 {object} ErrorResponse
// @Security    BearerAuth
// @Router      /agent/tools/{id} [get]
func (r *AgentToolsRoutes) describe(gctx *gin.Context) {
	var detail schemaapi.ToolSchemaDetail
	if values, present := gctx.GetQueryArray("schema"); present {
		if len(values) != 1 || values[0] == "" {
			apgin.WriteError(gctx, nil, httperr.BadRequest("schema must specify exactly one of none, compact, or full"))
			return
		}
		detail = schemaapi.ToolSchemaDetail(values[0])
	}

	ctx := gctx.Request.Context()
	descriptor, err := r.core.DescribeTool(
		ctx,
		auth.MustGetAuthFromGinContext(gctx),
		apid.ID(gctx.Param("id")),
		detail,
	)
	if err != nil {
		switch {
		case errors.Is(err, core.ErrNotFound):
			apgin.WriteError(gctx, nil, httperr.NotFound("Tool not found"))
		case errors.Is(err, core.ErrInvalidArgument):
			apgin.WriteError(gctx, nil, httperr.BadRequestErr(err, httperr.WithPublicErr(err)))
		default:
			apgin.WriteError(gctx, nil, httperr.InternalServerError(httperr.WithInternalErr(err)))
		}
		return
	}

	if err := descriptor.Validate(
		&common.ValidationContext{Ctx: ctx, Path: "$"},
	); err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerError(httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, descriptor)
}
