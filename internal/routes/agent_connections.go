package routes

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	coreiface "github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	schemaapiopenapi "github.com/rmorlok/authproxy/internal/schema/api/openapi"
)

var _ = schemaapiopenapi.ListAgentConnectionsResponseJson{}

// listConnections returns minimal identities for connections visible through
// at least one permitted current Tool or an independent proxy grant.
//
// @Summary     List permitted agent connections
// @Description Return minimal connection identities visible through permitted Tools or raw proxy grants, ordered by ID. canProxy reports effective raw proxy permission. Pass the opaque continuation token to obtain the next page; limit may be overridden per request or omitted to reuse the original limit.
// @Tags        agent
// @Produce     json
// @Param       limit    query int    false "Page size" minimum(1) maximum(100) default(5)
// @Param       continue query string false "Opaque continuation from the preceding page"
// @Success     200 {object} schemaapiopenapi.ListAgentConnectionsResponseJson
// @Failure     400 {object} ErrorResponse
// @Failure     401 {object} ErrorResponse
// @Failure     403 {object} ErrorResponse
// @Failure     410 {object} ErrorResponse
// @Failure     500 {object} ErrorResponse
// @Security    BearerAuth
// @Router      /agent/connections [get]
func (r *AgentToolsRoutes) listConnections(gctx *gin.Context) {
	query, err := bindAgentConnectionListQuery(gctx)
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.BadRequestErr(err, httperr.WithPublicErr(err)))
		return
	}
	// Core applies the effective grants for the request before exposing any
	// connection identities, including for actors without connections:list.
	page, err := r.core.ListAgentConnections(
		gctx.Request.Context(),
		auth.MustGetAuthFromGinContext(gctx),
		query,
	)
	if err != nil {
		switch {
		case errors.Is(err, coreiface.ErrStaleContinuation):
			apgin.WriteError(gctx, nil, httperr.Gone("continue token is stale; restart the list", httperr.WithInternalErr(err)))
		case errors.Is(err, coreiface.ErrInvalidArgument):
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

// bindAgentConnectionListQuery rejects ambiguous scalar occurrences before
// binding the canonical DTO. An empty limit is invalid, while an empty
// continuation has the same meaning as omission.
func bindAgentConnectionListQuery(gctx *gin.Context) (schemaapi.AgentConnectionListQuery, error) {
	var query schemaapi.AgentConnectionListQuery
	values, err := url.ParseQuery(gctx.Request.URL.RawQuery)
	if err != nil {
		return query, errors.New("invalid agent connection list query encoding")
	}

	for _, key := range []string{"limit", "continue"} {
		if len(values[key]) > 1 {
			return query, fmt.Errorf("%s must be specified at most once", key)
		}
	}

	if values.Has("limit") && values.Get("limit") == "" {
		return query, errors.New("limit requires a value")
	}

	if err := gctx.ShouldBindQuery(&query); err != nil {
		return query, err
	}

	return query, nil
}
