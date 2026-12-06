package routes

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/apid"
	coreIface "github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	schemaapiopenapi "github.com/rmorlok/authproxy/internal/schema/api/openapi"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
)

var (
	_ = schemaapiopenapi.ConnectionToolSetGenerationMigrationRequestJson{}
	_ = schemaapiopenapi.ConnectionToolSetGenerationMigrationResponseJson{}
)

// migrateToolSetGeneration authorizes both resources and starts migration of
// one installed binding. The response carries an actor-bound task token.
//
// @Summary		Migrate a connection's ToolSet binding
// @Description	Start migration of one installed ToolSet binding to a primary or active generation. Requires connections:update on the connection and toolsets:list/generations on the ToolSet. Use the returned task ID to track completion. Timeout defaults to 600 seconds and is capped at 1800 seconds.
// @Tags			connections
// @Accept			json
// @Produce		json
// @Param			id		path	string	true	"Connection ID"
// @Param			request	body	schemaapiopenapi.ConnectionToolSetGenerationMigrationRequestJson	true	"ToolSet migration action"
// @Success		200	{object}	schemaapiopenapi.ConnectionToolSetGenerationMigrationResponseJson
// @Failure		400	{object}	ErrorResponse
// @Failure		401	{object}	ErrorResponse
// @Failure		403	{object}	ErrorResponse
// @Failure		404	{object}	ErrorResponse
// @Failure		409	{object}	ErrorResponse
// @Failure		500	{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/connections/{id}/_migrateToolSetGeneration [post]
func (r *ConnectionsRoutes) migrateToolSetGeneration(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)
	writeError := func(err *httperr.Error) {
		apgin.WriteError(gctx, nil, err)
		val.MarkErrorReturn()
	}

	id, err := apid.Parse(gctx.Param("id"))
	if err != nil || id.ValidatePrefix(apid.PrefixConnection) != nil {
		writeError(httperr.BadRequest("a connection id is required"))
		return
	}

	// The connection ACL only needs the stored identity and namespace.
	connection, err := r.db.GetConnection(ctx, id)
	if err != nil {
		if errors.Is(err, database.ErrNotFound) {
			writeError(httperr.NotFound("connection not found"))
		} else {
			writeError(httperr.InternalServerError(httperr.WithInternalErr(err)))
		}
		return
	}
	if httpErr := val.ValidateHttpStatusError(connection); httpErr != nil {
		writeError(httpErr)
		return
	}

	// Deserialize the request
	var req schemaapi.ConnectionToolSetGenerationMigrationAction
	if err := apgin.BindActionJSON(
		gctx,
		&req,
		schemaapi.ConnectionToolSetGenerationMigrationActionKind,
	); err != nil {
		writeError(httperr.RequestValidationErr(err, httperr.WithPublicErr(err)))
		return
	}

	// Validate the request payload
	if err := validateConnectionActionIdentity(
		req.Metadata.Target,
		connection.Id,
		connection.Namespace,
		connection.Name,
	); err != nil {
		writeError(httperr.BadRequestErr(err, httperr.WithPublicErr(err)))
		return
	}

	// Validate the toolset exists
	ref := req.Spec.ToolSetRef
	toolSet, err := r.lookupMigrationToolSet(ctx, ref)
	if err != nil {
		if errors.Is(err, database.ErrNotFound) {
			writeError(httperr.NotFound("toolset not found"))
		} else {
			writeError(httperr.InternalServerError(httperr.WithInternalErr(err)))
		}
		return
	}

	// Check the same permission as an exact-generation read. The ToolSet can
	// live in an ancestor namespace that the connection grant does not cover.
	requestAuth := auth.MustGetAuthFromGinContext(gctx)
	if !requestAuth.Allows(
		toolSet.Namespace,
		"toolsets",          // resource
		"list/generations",  // verb
		toolSet.Id.String(), // id
	) {
		writeError(httperr.Forbidden("toolsets:list/generations is required on the target ToolSet"))
		return
	}

	if ref.HasNamespacedName() &&
		(ref.Namespace != toolSet.Namespace || ref.Name != toolSet.Name) {
		writeError(httperr.BadRequest("spec.toolSetRef namespace/name does not match its id"))
		return
	}

	var timeout time.Duration
	if seconds := req.Spec.TimeoutSeconds; seconds != nil {
		// Action validation bounds seconds before conversion to a duration.
		timeout = time.Duration(*seconds) * time.Second
	}

	task, err := r.core.MigrateToolSetBinding(
		ctx,
		id,
		toolSet.Id,
		ref.Generation,
		timeout,
	)
	if err != nil {
		writeError(toolSetMigrationHTTPError(err))
		return
	}

	taskID, err := task.
		BindToActor(requestAuth.MustGetActor()).
		ToSecureEncryptedString(ctx, r.encrypt)
	if err != nil {
		writeError(httperr.InternalServerError(httperr.WithInternalErr(err)))
		return
	}

	response := schemaapi.NewConnectionToolSetGenerationMigrationResponse(
		req.Metadata.Target,
		req.Spec,
		schemaapi.ConnectionToolSetActionStatus{
			TaskID: taskID,
		},
	)
	
	if err := apgin.RenderActionJSON(
		gctx,
		http.StatusOK,
		&response,
		schemaapi.ConnectionToolSetGenerationMigrationActionKind,
	); err != nil {
		writeError(httperr.InternalServerError(httperr.WithInternalErr(err)))
	}
}

// lookupMigrationToolSet resolves the live logical identity so authorization
// can run before inspecting the binding or target generation.
func (r *ConnectionsRoutes) lookupMigrationToolSet(ctx context.Context, ref meta.ObjectReference) (*database.ToolSet, error) {
	if ref.HasID() {
		return r.db.GetToolSet(ctx, apid.ID(ref.ID))
	}
	return r.db.GetToolSetByName(ctx, ref.Namespace, ref.Name)
}

// toolSetMigrationHTTPError maps admission failures to public messages. Storage
// and workflow failures remain in diagnostics rather than the response.
func toolSetMigrationHTTPError(err error) *httperr.Error {
	internal := httperr.WithInternalErr(err)
	switch {
	case errors.Is(err, coreIface.ErrInvalidArgument):
		return httperr.BadRequestErr(err, httperr.WithPublicErr(err))
	case errors.Is(err, coreIface.ErrNotFound):
		return httperr.NotFound("toolset binding or target generation not found", internal)
	case errors.Is(err, database.ErrToolSetInventoryGenerationConflict):
		return httperr.Conflict("target toolset generation must be primary or active", internal)
	case errors.Is(err, coreIface.ErrToolSetConflict):
		return httperr.Conflict("toolset binding cannot be migrated in its current state", internal)
	default:
		return httperr.InternalServerError(internal)
	}
}
