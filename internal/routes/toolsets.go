package routes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/config"
	"github.com/rmorlok/authproxy/internal/core"
	coreIface "github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	schemaapiopenapi "github.com/rmorlok/authproxy/internal/schema/api/openapi"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

var (
	_ = schemaapiopenapi.ToolSetJson{}
	_ = schemaapiopenapi.ToolSetPatchJson{}
	_ = schemaapiopenapi.ListToolSetsResponseJson{}
)

// ListToolSetsRequestQueryParams are the supported filters for GET /toolsets.
type ListToolSetsRequestQueryParams struct {
	Continue      *string `form:"continue"`
	LimitVal      *int32  `form:"limit"`
	NamespaceVal  *string `form:"namespace"`
	NameVal       *string `form:"name"`
	LabelSelector *string `form:"labelSelector"`
	OrderByVal    *string `form:"orderBy"`
}

// ListToolSetGenerationsRequestQueryParams page GET /toolsets/{id}/generations.
type ListToolSetGenerationsRequestQueryParams struct {
	Continue   *string `form:"continue"`
	LimitVal   *int32  `form:"limit"`
	OrderByVal *string `form:"orderBy"`
}

// ToolSetsRoutes serves ToolSet management: the logical resource, which owns
// identity, metadata, and the shared connection selector, and its generations,
// which own definitions and follow the Connector draft/primary/active lifecycle.
// These routes use the `toolsets` permission resource. They never install,
// migrate, or invoke generated Tools.
type ToolSetsRoutes struct {
	cfg         config.C
	core        coreIface.C
	authService auth.A
}

// writeToolSetError maps core ToolSet errors to the API error contract and
// marks the validator so the permission middleware does not report a missing check.
func writeToolSetError(gctx *gin.Context, val *auth.ResourcePermissionValidator, err error, id apid.ID) {
	switch {
	case errors.Is(err, core.ErrNotFound):
		apgin.WriteError(gctx, nil, httperr.NotFound(fmt.Sprintf("toolset '%s' not found", id), httperr.WithInternalErr(err)))
	case errors.Is(err, core.ErrDraftAlreadyExists):
		apgin.WriteError(gctx, nil, httperr.Conflict("toolset already has a draft generation; update it instead", httperr.WithInternalErr(err)))
	case errors.Is(err, core.ErrNotDraft):
		apgin.WriteError(gctx, nil, httperr.Conflict("published toolset generations are immutable; update the draft instead", httperr.WithInternalErr(err)))
	case errors.Is(err, core.ErrToolSetConflict):
		apgin.WriteError(gctx, nil, httperr.Conflict("toolset changed concurrently; reload it and retry", httperr.WithInternalErr(err)))
	case errors.Is(err, core.ErrInvalidArgument):
		apgin.WriteError(gctx, nil, httperr.BadRequestErr(err, httperr.WithPublicErr(err)))
	default:
		apgin.WriteError(gctx, nil, httperr.InternalServerError(httperr.WithInternalErr(err)))
	}
	val.MarkErrorReturn()
}

// parseToolSetID reads and validates the :id path parameter. It writes the
// error response and returns apid.Nil on failure.
func parseToolSetID(gctx *gin.Context, val *auth.ResourcePermissionValidator) apid.ID {
	id := apid.ID(gctx.Param("id"))
	if id.IsNil() || toolsetschema.ValidateID(id.String()) != nil {
		apgin.WriteError(gctx, nil, httperr.BadRequest("a toolset id is required"))
		val.MarkErrorReturn()
		return apid.Nil
	}
	return id
}

// parseToolSetGeneration reads the positive :generation path parameter. It
// writes the error response and returns zero on failure.
func parseToolSetGeneration(gctx *gin.Context, val *auth.ResourcePermissionValidator) uint64 {
	generation, err := strconv.ParseUint(gctx.Param("generation"), 10, 63)
	if err != nil || generation == 0 {
		apgin.WriteError(gctx, nil, httperr.BadRequest("generation must be a positive integer"))
		val.MarkErrorReturn()
		return 0
	}
	return generation
}

// loadToolSet reads a ToolSet's default projection for an ID route and checks
// the caller's permission on its namespace. Every generation shares the logical
// namespace, so this also authorizes generation routes. It writes the error
// response and returns nil on failure.
func (r *ToolSetsRoutes) loadToolSet(
	gctx *gin.Context,
	val *auth.ResourcePermissionValidator,
) coreIface.ToolSet {
	id := parseToolSetID(gctx, val)
	if id.IsNil() {
		return nil
	}

	toolSet, err := r.core.GetToolSet(gctx.Request.Context(), id)
	if err != nil {
		writeToolSetError(gctx, val, err, id)
		return nil
	}

	if httpErr := val.ValidateHttpStatusError(toolSet); httpErr != nil {
		apgin.WriteError(gctx, nil, httpErr)
		return nil
	}

	return toolSet
}

// renderToolSet writes a canonical ToolSet resource response.
func renderToolSet(
	gctx *gin.Context,
	val *auth.ResourcePermissionValidator,
	status int,
	toolSet coreIface.ToolSet,
) {
	if err := apgin.RenderResourceJSON(gctx, status, toolSet.GetResource()); err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerError(httperr.WithInternalErr(err)))
		val.MarkErrorReturn()
	}
}

// renderToolSetPage writes a ToolSetList of the permitted items.
func renderToolSetPage(
	gctx *gin.Context,
	val *auth.ResourcePermissionValidator,
	page pagination.PageResult[coreIface.ToolSet],
) {
	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewListToolSetsResponseJson(
		util.Map(auth.FilterForValidatedResources(val, page.Results), func(toolSet coreIface.ToolSet) toolsetschema.ToolSet {
			return *toolSet.GetResource()
		}),
		page.Cursor,
	))
}

// @Summary		Get toolset
// @Description	Get a ToolSet's default projection: its primary generation, otherwise its draft. The connection selector is always the current shared selector.
// @Tags			toolsets
// @Accept			json
// @Produce		json
// @Param			id	path		string	true	"ToolSet ID"
// @Success		200	{object}	schemaapiopenapi.ToolSetJson
// @Failure		400	{object}	ErrorResponse
// @Failure		401	{object}	ErrorResponse
// @Failure		403	{object}	ErrorResponse
// @Failure		404	{object}	ErrorResponse
// @Failure		500	{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/toolsets/{id} [get]
func (r *ToolSetsRoutes) get(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	if toolSet := r.loadToolSet(gctx, val); toolSet != nil {
		renderToolSet(gctx, val, http.StatusOK, toolSet)
	}
}

// @Summary		Create toolset
// @Description	Create a ToolSet and its first generation. Every explicit template is compiled first. An explicit source can publish immediately with spec.release.desiredState primary. OpenAPI sources can be created as drafts and captured using the source refresh action.
// @Tags			toolsets
// @Accept			json
// @Produce		json
// @Param			request	body		schemaapiopenapi.ToolSetJson	true	"ToolSet to create"
// @Success		201		{object}	schemaapiopenapi.ToolSetJson
// @Failure		400		{object}	ErrorResponse
// @Failure		401		{object}	ErrorResponse
// @Failure		403		{object}	ErrorResponse
// @Failure		409		{object}	ErrorResponse
// @Failure		500		{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/toolsets [post]
func (r *ToolSetsRoutes) create(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)

	var req toolsetschema.ToolSet
	if err := apgin.BindResourceJSON(gctx, &req, meta.ValidationModeCreate); err != nil {
		apgin.WriteError(gctx, nil, httperr.RequestValidationErr(err, httperr.WithPublicErr(err)))
		val.MarkErrorReturn()
		return
	}

	if err := val.ValidateNamespace(req.Metadata.Namespace); err != nil {
		apgin.WriteError(gctx, nil, httperr.Forbidden(err.Error(), httperr.WithInternalErr(err)))
		val.MarkErrorReturn()
		return
	}

	toolSet, err := r.core.CreateToolSet(ctx, &req)
	if err != nil {
		if conflictErr := resourceNameConflictError(err, "toolset", req.Metadata.Name, req.Metadata.Namespace); conflictErr != nil {
			apgin.WriteError(gctx, nil, conflictErr)
			val.MarkErrorReturn()
			return
		}
		writeToolSetError(gctx, val, err, apid.Nil)
		return
	}

	renderToolSet(gctx, val, http.StatusCreated, toolSet)
}

// @Summary		List toolsets
// @Description	List ToolSets visible to the caller, each in its default projection
// @Tags			toolsets
// @Accept			json
// @Produce		json
// @Param			continue		query		string	false	"Opaque continuation token from the preceding page"
// @Param			limit			query		integer	false	"Maximum number of results to return (default 50, max 100)"
// @Param			namespace		query		string	false	"Filter by namespace matcher"
// @Param			name			query		string	false	"Filter by exact name"
// @Param			labelSelector	query		string	false	"Filter by label selector"
// @Param			orderBy			query		string	false	"Order by id, namespace, name, created_at, or updated_at, optionally followed by asc or desc (e.g., 'created_at desc'). Defaults to id."
// @Success		200				{object}	schemaapiopenapi.ListToolSetsResponseJson
// @Failure		400				{object}	ErrorResponse
// @Failure		401				{object}	ErrorResponse
// @Failure		410				{object}	ErrorResponse
// @Failure		500				{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/toolsets [get]
func (r *ToolSetsRoutes) list(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)

	var req ListToolSetsRequestQueryParams
	if err := gctx.ShouldBindQuery(&req); err != nil {
		apgin.WriteError(gctx, nil, httperr.RequestValidationErr(err, httperr.WithPublicErr(err)))
		val.MarkErrorReturn()
		return
	}

	var ex coreIface.ListToolSetsExecutor
	if req.Continue != nil {
		var err error
		ex, err = r.core.ListToolSetsFromCursor(ctx, *req.Continue)
		if err != nil {
			apgin.WriteError(gctx, nil, continueTokenError(err))
			val.MarkErrorReturn()
			return
		}
		if req.LimitVal != nil {
			if *req.LimitVal < 1 {
				apgin.WriteError(gctx, nil, httperr.BadRequest("limit must be positive"))
				val.MarkErrorReturn()
				return
			}
			ex.OverrideLimit(*req.LimitVal)
		}
	} else {
		b := r.core.
			ListToolSetsBuilder().
			ForNamespaceMatchers(val.GetEffectiveNamespaceMatchers(req.NamespaceVal))
		if req.LimitVal != nil {
			if *req.LimitVal < 1 {
				apgin.WriteError(gctx, nil, httperr.BadRequest("limit must be positive"))
				val.MarkErrorReturn()
				return
			}
			b = b.Limit(*req.LimitVal)
		}
		if req.NameVal != nil {
			name := scommon.ResourceName(*req.NameVal)
			if err := name.Validate(); err != nil {
				apgin.WriteError(gctx, nil, httperr.BadRequestf("invalid toolset name: %s", err.Error()))
				val.MarkErrorReturn()
				return
			}
			b = b.ForName(name)
		}
		if req.LabelSelector != nil {
			b = b.ForLabelSelector(*req.LabelSelector)
		}
		if req.OrderByVal != nil {
			field, order, ok := parseListOrderBy(gctx, val, *req.OrderByVal, database.IsValidToolSetOrderByField[database.ToolSetOrderByField])
			if !ok {
				return
			}
			b = b.OrderBy(field, order)
		}
		ex = b
	}

	result := ex.FetchPage(ctx)
	if result.Error != nil {
		writeToolSetError(gctx, val, result.Error, apid.Nil)
		return
	}

	renderToolSetPage(gctx, val, result)
}

// @Summary		Update toolset
// @Description	Patch a ToolSet through its logical endpoint. Metadata and spec.connectionSelector change the logical ToolSet without creating a generation or migrating connections. spec.definition and spec.release edit the draft, cloning the newest generation into one if needed. A definition sent with desiredState primary is published; desiredState primary alone is already satisfied by an existing primary, so publish a pending draft through its generation endpoint.
// @Tags			toolsets
// @Accept			json
// @Produce		json
// @Param			id		path		string								true	"ToolSet ID"
// @Param			request	body		schemaapiopenapi.ToolSetPatchJson	true	"Update request"
// @Success		200		{object}	schemaapiopenapi.ToolSetJson
// @Failure		400		{object}	ErrorResponse
// @Failure		401		{object}	ErrorResponse
// @Failure		403		{object}	ErrorResponse
// @Failure		404		{object}	ErrorResponse
// @Failure		409		{object}	ErrorResponse
// @Failure		500		{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/toolsets/{id} [patch]
func (r *ToolSetsRoutes) update(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)

	var req toolsetschema.ToolSetPatch
	if err := apgin.BindResourceJSON(gctx, &req, meta.ValidationModeUpdate); err != nil {
		apgin.WriteError(gctx, nil, httperr.RequestValidationErr(err, httperr.WithPublicErr(err)))
		val.MarkErrorReturn()
		return
	}

	toolSet := r.loadToolSet(gctx, val)
	if toolSet == nil {
		return
	}

	updated, err := r.core.UpdateToolSet(ctx, toolSet.GetId(), &req)
	if err != nil {
		if req.Metadata != nil && req.Metadata.Name != nil {
			if conflictErr := resourceNameConflictError(
				err,
				"toolset",
				*req.Metadata.Name,
				toolSet.GetNamespace(),
			); conflictErr != nil {
				apgin.WriteError(gctx, nil, conflictErr)
				val.MarkErrorReturn()
				return
			}
		}
		writeToolSetError(gctx, val, err, toolSet.GetId())
		return
	}

	renderToolSet(gctx, val, http.StatusOK, updated)
}

// refreshSource checks update permission on the ToolSet and returns the draft
// with its refreshed snapshot. Core authorizes each credentialed source fetch.
//
// @Summary		Refresh a ToolSet's OpenAPI source
// @Description	Capture the configured OpenAPI source and references into an editable draft. If no draft exists, clone the newest live generation. A source import failure keeps the last successful snapshot and records diagnostics on the draft generation. Returns the draft on success. Requires toolsets:update and connections:proxy on each connection used to fetch a document.
// @Tags			toolsets
// @Produce		json
// @Param			id	path	string	true	"ToolSet ID"
// @Success		200	{object}	schemaapiopenapi.ToolSetJson
// @Failure		400	{object}	ErrorResponse
// @Failure		401	{object}	ErrorResponse
// @Failure		403	{object}	ErrorResponse
// @Failure		404	{object}	ErrorResponse
// @Failure		409	{object}	ErrorResponse
// @Failure		500	{object}	ErrorResponse
// @Failure		502	{object}	ErrorResponse	"Source fetch failed"
// @Failure		504	{object}	ErrorResponse	"Source refresh timed out"
// @Security		BearerAuth
// @Router			/toolsets/{id}/_refreshSource [post]
func (r *ToolSetsRoutes) refreshSource(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	toolSet := r.loadToolSet(gctx, val)
	if toolSet == nil {
		return
	}

	draft, err := r.core.RefreshToolSetSource(
		gctx.Request.Context(),
		auth.MustGetAuthFromGinContext(gctx),
		toolSet.GetId(),
	)
	if err != nil {
		writeToolSetSourceRefreshError(gctx, val, err, toolSet.GetId())
		return
	}

	renderToolSet(gctx, val, http.StatusOK, draft)
}

// writeToolSetSourceRefreshError distinguishes source failures from errors
// loading or modifying the ToolSet. Upstream details are limited to redacted
// fetch errors. Missing and inaccessible source connections respond alike.
func writeToolSetSourceRefreshError(
	gctx *gin.Context,
	val *auth.ResourcePermissionValidator,
	err error,
	id apid.ID,
) {
	var publicErr *httperr.Error
	var fetchErr coreIface.ToolSetSourceFetchError

	switch {
	case errors.Is(err, coreIface.ErrToolSetFetchConnectionNotFound):
		publicErr = httperr.NotFound(coreIface.ErrToolSetFetchConnectionNotFound.Error(), httperr.WithInternalErr(err))
	case errors.Is(err, coreIface.ErrToolSetFetchConnectionUnavailable):
		publicErr = httperr.Conflict("connection is unavailable: source refresh requires a configured connection", httperr.WithInternalErr(err))
	case errors.Is(err, context.DeadlineExceeded):
		publicErr = httperr.New(http.StatusGatewayTimeout, "OpenAPI source refresh timed out", httperr.WithInternalErr(err))
	case errors.As(err, &fetchErr):
		publicErr = httperr.New(http.StatusBadGateway, fetchErr.Error(), httperr.WithInternalErr(err))
	default:
		writeToolSetError(gctx, val, err, id)
		return
	}

	apgin.WriteError(gctx, nil, publicErr)
	val.MarkErrorReturn()
}

// @Summary		Delete toolset
// @Description	Soft delete a ToolSet. All of its generations become unreadable immediately.
// @Tags			toolsets
// @Accept			json
// @Produce		json
// @Param			id	path	string	true	"ToolSet ID"
// @Success		204	"No Content"
// @Failure		400	{object}	ErrorResponse
// @Failure		401	{object}	ErrorResponse
// @Failure		403	{object}	ErrorResponse
// @Failure		500	{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/toolsets/{id} [delete]
func (r *ToolSetsRoutes) delete(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)

	id := parseToolSetID(gctx, val)
	if id.IsNil() {
		return
	}

	toolSet, err := r.core.GetToolSet(ctx, id)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			// Deletion is idempotent, matching other resource routes.
			gctx.Status(http.StatusNoContent)
			val.MarkValidated()
			return
		}
		writeToolSetError(gctx, val, err, id)
		return
	}

	if httpErr := val.ValidateHttpStatusError(toolSet); httpErr != nil {
		apgin.WriteError(gctx, nil, httpErr)
		return
	}

	if err := r.core.DeleteToolSet(ctx, id); err != nil && !errors.Is(err, core.ErrNotFound) {
		writeToolSetError(gctx, val, err, id)
		return
	}

	gctx.Status(http.StatusNoContent)
}

// @Summary		List toolset generations
// @Description	List a ToolSet's generations, oldest first by default. Each projects the current shared connection selector.
// @Tags			toolsets
// @Accept			json
// @Produce		json
// @Param			id		path		string	true	"ToolSet ID"
// @Param			continue	query		string	false	"Opaque continuation token from the preceding page"
// @Param			limit	query		integer	false	"Maximum number of results to return (default 50, max 100)"
// @Param			orderBy	query		string	false	"Order by generation, state, created_at, or updated_at, optionally followed by asc or desc (e.g., 'created_at desc'). Defaults to generation ascending (oldest first)."
// @Success		200		{object}	schemaapiopenapi.ListToolSetsResponseJson
// @Failure		400		{object}	ErrorResponse
// @Failure		401		{object}	ErrorResponse
// @Failure		403		{object}	ErrorResponse
// @Failure		404		{object}	ErrorResponse
// @Failure		410		{object}	ErrorResponse
// @Failure		500		{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/toolsets/{id}/generations [get]
func (r *ToolSetsRoutes) listGenerations(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)

	var req ListToolSetGenerationsRequestQueryParams
	if err := gctx.ShouldBindQuery(&req); err != nil {
		apgin.WriteError(gctx, nil, httperr.RequestValidationErr(err, httperr.WithPublicErr(err)))
		val.MarkErrorReturn()
		return
	}
	if req.LimitVal != nil && *req.LimitVal < 1 {
		apgin.WriteError(gctx, nil, httperr.BadRequest("limit must be positive"))
		val.MarkErrorReturn()
		return
	}

	toolSet := r.loadToolSet(gctx, val)
	if toolSet == nil {
		return
	}

	var ex coreIface.ListToolSetGenerationsExecutor
	if req.Continue != nil {
		var err error
		ex, err = r.core.ListToolSetGenerationsFromCursor(ctx, *req.Continue)
		if err != nil {
			apgin.WriteError(gctx, nil, continueTokenError(err))
			val.MarkErrorReturn()
			return
		}
		if req.LimitVal != nil {
			ex.OverrideLimit(*req.LimitVal)
		}
	} else {
		b := r.core.ListToolSetGenerationsBuilder().ForToolSetId(toolSet.GetId())
		if req.LimitVal != nil {
			b = b.Limit(*req.LimitVal)
		}
		if req.OrderByVal != nil {
			field, order, ok := parseListOrderBy(gctx, val, *req.OrderByVal, database.IsValidToolSetGenerationOrderByField[database.ToolSetGenerationOrderByField])
			if !ok {
				return
			}
			b = b.OrderBy(field, order)
		}
		ex = b
	}

	result := ex.FetchPage(ctx)
	if result.Error != nil {
		writeToolSetError(gctx, val, result.Error, toolSet.GetId())
		return
	}

	// A continuation token carries its own ToolSet; refuse one minted for another path.
	if len(result.Results) > 0 && result.Results[0].GetId() != toolSet.GetId() {
		apgin.WriteError(gctx, nil, httperr.BadRequest("continue token does not belong to this toolset"))
		val.MarkErrorReturn()
		return
	}

	renderToolSetPage(gctx, val, result)
}

// @Summary		Get toolset generation
// @Description	Get one ToolSet generation projected with the current shared connection selector
// @Tags			toolsets
// @Accept			json
// @Produce		json
// @Param			id			path		string	true	"ToolSet ID"
// @Param			generation	path		integer	true	"Generation number"
// @Success		200			{object}	schemaapiopenapi.ToolSetJson
// @Failure		400			{object}	ErrorResponse
// @Failure		401			{object}	ErrorResponse
// @Failure		403			{object}	ErrorResponse
// @Failure		404			{object}	ErrorResponse
// @Failure		500			{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/toolsets/{id}/generations/{generation} [get]
func (r *ToolSetsRoutes) getGeneration(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)

	toolSet := r.loadToolSet(gctx, val)
	if toolSet == nil {
		return
	}
	generation := parseToolSetGeneration(gctx, val)
	if generation == 0 {
		return
	}

	result, err := r.core.GetToolSetGeneration(ctx, toolSet.GetId(), generation)
	if err != nil {
		writeToolSetError(gctx, val, err, toolSet.GetId())
		return
	}

	renderToolSet(gctx, val, http.StatusOK, result)
}

// @Summary		Create toolset generation
// @Description	Create a draft generation cloned from the newest generation. An optional patch may replace spec.definition or request desiredState primary to publish it. Metadata and connection selector changes are rejected here. Returns 409 if a draft already exists.
// @Tags			toolsets
// @Accept			json
// @Produce		json
// @Param			id		path		string								true	"ToolSet ID"
// @Param			request	body		schemaapiopenapi.ToolSetPatchJson	false	"Optional generation patch"
// @Success		201		{object}	schemaapiopenapi.ToolSetJson
// @Failure		400		{object}	ErrorResponse
// @Failure		401		{object}	ErrorResponse
// @Failure		403		{object}	ErrorResponse
// @Failure		404		{object}	ErrorResponse
// @Failure		409		{object}	ErrorResponse
// @Failure		500		{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/toolsets/{id}/generations [post]
func (r *ToolSetsRoutes) createGeneration(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)

	var patch *toolsetschema.ToolSetPatch
	if gctx.Request.ContentLength != 0 {
		var req toolsetschema.ToolSetPatch
		if err := apgin.BindResourceJSON(gctx, &req, meta.ValidationModeUpdate); err != nil {
			apgin.WriteError(gctx, nil, httperr.RequestValidationErr(err, httperr.WithPublicErr(err)))
			val.MarkErrorReturn()
			return
		}
		patch = &req
	}

	toolSet := r.loadToolSet(gctx, val)
	if toolSet == nil {
		return
	}

	result, err := r.core.CreateToolSetGeneration(ctx, toolSet.GetId(), patch)
	if err != nil {
		writeToolSetError(gctx, val, err, toolSet.GetId())
		return
	}

	renderToolSet(gctx, val, http.StatusCreated, result)
}

// @Summary		Update toolset generation
// @Description	Patch one draft generation's spec.definition or publish it with desiredState primary, which demotes the previous primary to active without migrating connections. Metadata and connection selector changes are rejected here. Published generations are immutable; an empty or primary-only patch on one is a no-op.
// @Tags			toolsets
// @Accept			json
// @Produce		json
// @Param			id			path		string								true	"ToolSet ID"
// @Param			generation	path		integer								true	"Generation number"
// @Param			request		body		schemaapiopenapi.ToolSetPatchJson	true	"Generation patch"
// @Success		200			{object}	schemaapiopenapi.ToolSetJson
// @Failure		400			{object}	ErrorResponse
// @Failure		401			{object}	ErrorResponse
// @Failure		403			{object}	ErrorResponse
// @Failure		404			{object}	ErrorResponse
// @Failure		409			{object}	ErrorResponse
// @Failure		500			{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/toolsets/{id}/generations/{generation} [patch]
func (r *ToolSetsRoutes) updateGeneration(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)

	var req toolsetschema.ToolSetPatch
	if err := apgin.BindResourceJSON(gctx, &req, meta.ValidationModeUpdate); err != nil {
		apgin.WriteError(gctx, nil, httperr.RequestValidationErr(err, httperr.WithPublicErr(err)))
		val.MarkErrorReturn()
		return
	}

	toolSet := r.loadToolSet(gctx, val)
	if toolSet == nil {
		return
	}
	generation := parseToolSetGeneration(gctx, val)
	if generation == 0 {
		return
	}

	result, err := r.core.UpdateToolSetGeneration(ctx, toolSet.GetId(), generation, &req)
	if err != nil {
		writeToolSetError(gctx, val, err, toolSet.GetId())
		return
	}

	renderToolSet(gctx, val, http.StatusOK, result)
}

// Register mounts the ToolSet management routes with `toolsets` resource
// permissions. Generation reads use list/generations, generation creation uses
// create, and draft edits, source refresh, and publication use update.
func (r *ToolSetsRoutes) Register(g gin.IRouter) {
	idExtractor := func(toolSet interface{}) string {
		return string(toolSet.(coreIface.ToolSet).GetId())
	}
	route := func(verb string, withID bool) gin.HandlerFunc {
		b := r.authService.NewRequiredBuilder().
			ForResource("toolsets").
			ForIdExtractor(idExtractor).
			ForVerb(verb)
		if withID {
			b = b.ForIdField("id")
		}
		return b.Build()
	}

	g.GET("/toolsets", route("list", false), r.list)
	g.POST("/toolsets", route("create", false), r.create)
	g.GET("/toolsets/:id", route("get", true), r.get)
	g.PATCH("/toolsets/:id", route("update", true), r.update)
	g.DELETE("/toolsets/:id", route("delete", true), r.delete)
	g.POST("/toolsets/:id/_refreshSource", route("update", true), r.refreshSource)
	g.GET("/toolsets/:id/generations", route("list/generations", true), r.listGenerations)
	g.POST("/toolsets/:id/generations", route("create", true), r.createGeneration)
	g.GET("/toolsets/:id/generations/:generation", route("list/generations", true), r.getGeneration)
	g.PATCH("/toolsets/:id/generations/:generation", route("update", true), r.updateGeneration)
}

// NewToolSetsRoutes constructs the ToolSet management routes.
func NewToolSetsRoutes(cfg config.C, authService auth.A, c coreIface.C) *ToolSetsRoutes {
	return &ToolSetsRoutes{
		cfg:         cfg,
		authService: authService,
		core:        c,
	}
}
