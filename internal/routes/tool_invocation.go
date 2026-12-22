package routes

import (
	"errors"
	"math"
	"net/http"

	"github.com/gin-gonic/gin"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/apid"
	coreiface "github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	schemaapiopenapi "github.com/rmorlok/authproxy/internal/schema/api/openapi"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
)

var (
	_ = schemaapiopenapi.ToolInvokeRequestJson{}
	_ = schemaapiopenapi.ToolInvokeResponseJson{}
)

// toolInvocationEnvelopeBytes allows action metadata, formatting, and the
// optional revision condition in addition to the argument JSON allowance.
const toolInvocationEnvelopeBytes = 64 << 10

// toolInvocationBodyLimitBytes bounds the complete HTTP action before JSON decoding.
// The core independently enforces the server and authored argument limits on
// the captured Tool revision. Clamp before adding overhead to avoid overflow.
func (r *ToolsRoutes) toolInvocationBodyLimitBytes() int64 {
	limit := uint64(sconfig.DefaultToolInvocationMaxInputBytes)
	if r.cfg != nil {
		root := r.cfg.GetRoot()
		if root != nil && root.Tools != nil &&
			root.Tools.Invocation != nil &&
			root.Tools.Invocation.MaxInputBytes != nil {
			limit = root.Tools.Invocation.MaxInputBytes.Value()
		}
	}

	return int64(min(limit, math.MaxInt64-toolInvocationEnvelopeBytes)) + toolInvocationEnvelopeBytes
}

// invoke executes one Tool by ID and returns the completed rich result.
//
// @Summary     Invoke a Tool
// @Description Invoke through a matching Tool verb on the bound connection. Denied and missing Tools both return 404. An authorized stale expectedRevision returns 409. A formed Tool result, including a Tool error, returns 200.
// @Tags        tools
// @Accept      json
// @Produce     json
// @Param       id path string true "Tool ID"
// @Param       request body schemaapiopenapi.ToolInvokeRequestJson true "Tool invocation action"
// @Success     200 {object} schemaapiopenapi.ToolInvokeResponseJson
// @Failure     400 {object} ErrorResponse
// @Failure     401 {object} ErrorResponse
// @Failure     403 {object} ErrorResponse
// @Failure     404 {object} ErrorResponse
// @Failure     409 {object} ErrorResponse
// @Failure     413 {object} ErrorResponse
// @Failure     500 {object} ErrorResponse
// @Security    BearerAuth
// @Router      /tools/{id}/_invoke [post]
func (r *ToolsRoutes) invoke(gctx *gin.Context) {
	id, err := apid.Parse(gctx.Param("id"))
	if err != nil || id.IsNil() || id.ValidatePrefix(apid.PrefixTool) != nil {
		apgin.WriteError(gctx, nil, httperr.BadRequest("a tool id is required"))
		return
	}

	// Bound the full action even when the request has no Content-Length. The
	// argument bytes alone are bounded again after the core authorizes the Tool.
	if gctx.Request.Body != nil {
		gctx.Request.Body = http.MaxBytesReader(
			gctx.Writer,
			gctx.Request.Body,
			r.toolInvocationBodyLimitBytes(),
		)
	}

	var req schemaapi.ToolInvokeRequest
	if err := apgin.BindActionJSON(gctx, &req, schemaapi.ToolInvokeActionKind); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			apgin.WriteError(gctx, nil, httperr.New(http.StatusRequestEntityTooLarge, "Tool invocation action exceeds the request size limit"))
		} else {
			apgin.WriteError(gctx, nil, httperr.RequestValidationErr(err, httperr.WithResponseMsg("invalid Tool invocation action")))
		}
		return
	}

	if req.Metadata.Target.ID != id.String() {
		apgin.WriteError(gctx, nil, httperr.BadRequest("metadata.target.id must match the URL Tool ID"))
		return
	}

	// The connection ID, namespace, and accepted aliases come from the exact
	// revision captured for execution. Forward the request's effective actor
	// and JWT permissions so core can make the complete authorization decision.
	result, err := r.core.InvokeTool(
		gctx.Request.Context(),
		auth.MustGetAuthFromGinContext(gctx),
		id,
		req.Spec.ExpectedRevision,
		req.Spec.Arguments,
	)
	if err != nil {
		switch {
		case errors.Is(err, coreiface.ErrNotFound):
			apgin.WriteError(gctx, nil, httperr.NotFound("Tool not found"))
		case errors.Is(err, coreiface.ErrToolRevisionChanged):
			apgin.WriteError(gctx, nil, httperr.Conflict("TOOL_REVISION_CHANGED"))
		case errors.Is(err, coreiface.ErrInvalidArgument):
			apgin.WriteError(gctx, nil, httperr.BadRequest("invalid Tool invocation request"))
		default:
			// Preserve a dependency error for diagnostics without forwarding any
			// public message that an underlying HTTP error may contain.
			apgin.WriteError(gctx, nil, httperr.NewWithErr(http.StatusInternalServerError, err))
		}
		return
	}
	if result == nil {
		apgin.WriteError(
			gctx,
			nil, // logger
			httperr.InternalServerError(httperr.WithInternalErr(errors.New("Tool invocation returned no result"))),
		)
		return
	}

	response := schemaapi.NewToolInvokeResponse(req.Metadata.Target, *result)
	if err := apgin.RenderActionJSON(
		gctx,
		http.StatusOK,
		&response,
		schemaapi.ToolInvokeActionKind,
	); err != nil {
		apgin.WriteError(
			gctx,
			nil, // logger
			httperr.InternalServerError(httperr.WithInternalErr(err)),
		)
	}
}
