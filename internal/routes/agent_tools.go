package routes

import (
	"errors"
	"net/http"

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

// AgentToolsRoutes exposes Tool usage metadata gated by the captured Tool's
// invocation grants on its connection.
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

// Register mounts Tool discovery under the API version. Responses are scoped
// to the caller's effective grants, so neither success nor denial is cacheable.
func (r *AgentToolsRoutes) Register(g gin.IRouter) {
	g.GET("/agent/tools/:id", func(gctx *gin.Context) {
		gctx.Header("Cache-Control", "private, no-store")
		gctx.Next()
	}, r.auth.Required(), r.describe)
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
