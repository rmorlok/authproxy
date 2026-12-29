package routes

import (
	"errors"
	"net/http"
	"reflect"
	"time"

	wfbackend "github.com/cschleiden/go-workflows/backend"
	wfhistory "github.com/cschleiden/go-workflows/backend/history"
	wfcore "github.com/cschleiden/go-workflows/core"
	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apasynq"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/config"
	"github.com/rmorlok/authproxy/internal/encrypt"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	schemaapiopenapi "github.com/rmorlok/authproxy/internal/schema/api/openapi"
	"github.com/rmorlok/authproxy/internal/tasks"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
)

// TaskRoutes polls actor-bound task tokens independently of the resource that
// started the task. The workflow reader is scoped to the token's execution.
type TaskRoutes struct {
	cfg            config.C
	auth           auth.A
	encrypt        encrypt.E
	asynqInspector apasynq.Inspector
	workflowClient apworkflows.TaskReader
}

// Keep the OpenAPI adapter visible to the compiler; swaggo resolves it from
// the response annotation below.
var _ = schemaapiopenapi.TaskJson{}

func TaskInfoToJson(encryptedID string, ti *asynq.TaskInfo) *schemaapi.TaskJson {
	ts := schemaapi.TaskStateUnknown
	switch ti.State {
	case asynq.TaskStateActive:
		ts = schemaapi.TaskStateActive
	case asynq.TaskStatePending:
		ts = schemaapi.TaskStatePending
	case asynq.TaskStateScheduled:
		ts = schemaapi.TaskStateScheduled
	case asynq.TaskStateRetry:
		ts = schemaapi.TaskStateRetry
	case asynq.TaskStateArchived:
		// Archived implies that retries were exhausted. See documentation:
		// https://github.com/hibiken/asynq/wiki/Life-of-a-Task
		ts = schemaapi.TaskStateFailed
	case asynq.TaskStateCompleted:
		ts = schemaapi.TaskStateCompleted
	case asynq.TaskStateAggregating:
		// This isn't something we need to expose to clients. Just flag the task as pending work.
		ts = schemaapi.TaskStatePending
	}

	updatedAt := time.Time{}
	if ti.LastFailedAt.After(updatedAt) {
		updatedAt = ti.LastFailedAt
	}
	if ti.CompletedAt.After(updatedAt) {
		updatedAt = ti.CompletedAt
	}

	var updatedAtPtr *time.Time
	if !updatedAt.IsZero() {
		updatedAtPtr = &updatedAt
	}

	result := schemaapi.NewTaskJson(encryptedID, ti.Type, ts, updatedAtPtr)
	return &result
}

func WorkflowTaskInfoToJson(encryptedID string, ti *tasks.TaskInfo, state wfcore.WorkflowInstanceState) *schemaapi.TaskJson {
	ts := schemaapi.TaskStateUnknown
	switch state {
	case wfcore.WorkflowInstanceStateActive:
		ts = schemaapi.TaskStateActive
	case wfcore.WorkflowInstanceStateContinuedAsNew, wfcore.WorkflowInstanceStateFinished:
		ts = schemaapi.TaskStateCompleted
	}

	result := schemaapi.NewTaskJson(encryptedID, ti.WorkflowName, ts, nil)
	return &result
}

func WorkflowTaskInfoStateFromHistory(state wfcore.WorkflowInstanceState, historyEvents []*wfhistory.Event) schemaapi.TaskState {
	switch state {
	case wfcore.WorkflowInstanceStateActive:
		return schemaapi.TaskStateActive
	case wfcore.WorkflowInstanceStateContinuedAsNew:
		return schemaapi.TaskStateCompleted
	case wfcore.WorkflowInstanceStateFinished:
		for i := len(historyEvents) - 1; i >= 0; i-- {
			event := historyEvents[i]
			if event == nil {
				continue
			}
			switch event.Type {
			case wfhistory.EventType_WorkflowExecutionCanceled, wfhistory.EventType_WorkflowExecutionTerminated:
				return schemaapi.TaskStateFailed
			case wfhistory.EventType_WorkflowExecutionFinished:
				if workflowCompletionHasError(event.Attributes) {
					return schemaapi.TaskStateFailed
				}
				return schemaapi.TaskStateCompleted
			}
		}
		return schemaapi.TaskStateCompleted
	default:
		return schemaapi.TaskStateUnknown
	}
}

func workflowCompletionHasError(attrs any) bool {
	v := reflect.ValueOf(attrs)
	if !v.IsValid() {
		return false
	}
	if v.Kind() == reflect.Ptr {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return false
	}

	errorField := v.FieldByName("Error")
	return errorField.IsValid() && !errorField.IsZero()
}

// @Summary		Get task status
// @Description	Get the status of a background task by its encrypted task info
// @Tags			tasks
// @Accept			json
// @Produce		json
// @Param			encryptedTaskInfo	path		string	true	"Encrypted task info token"
// @Success		200					{object}	schemaapiopenapi.TaskJson
// @Failure		400					{object}	ErrorResponse
// @Failure		401					{object}	ErrorResponse
// @Failure		403					{object}	ErrorResponse
// @Failure		404					{object}	ErrorResponse
// @Failure		500					{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/tasks/{encryptedTaskInfo} [get]
func (r *TaskRoutes) get(gctx *gin.Context) {
	ctx := gctx.Request.Context()

	ra := auth.GetAuthFromGinContext(gctx)
	if !ra.IsAuthenticated() {
		apgin.WriteError(gctx, nil, httperr.UnauthorizedMsg("unauthorized"))
		return
	}

	encryptedTaskInfo := gctx.Param("encryptedTaskInfo")
	if encryptedTaskInfo == "" {
		apgin.WriteError(gctx, nil, httperr.BadRequest("id is required"))
	}

	ti, err := tasks.FromSecureEncryptedString(ctx, r.encrypt, encryptedTaskInfo)
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.BadRequest("invalid task info", httperr.WithInternalErr(err)))
		return
	}

	// This really shouldn't happen
	if ti == nil {
		apgin.WriteError(gctx, nil, httperr.NotFound("connection not found"))
		return
	}

	if ti.ActorId != apid.Nil && ti.ActorId != ra.MustGetActor().Id {
		apgin.WriteError(gctx, nil, httperr.Forbidden("not authorized to view task"))
		return
	}

	if ti.TrackedVia == tasks.TrackedViaWorkflow {
		if r.workflowClient == nil {
			apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("workflow task tracking is not configured"))
			return
		}
		if ti.WorkflowInstanceId == "" || ti.WorkflowExecutionId == "" || ti.WorkflowName == "" {
			apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("invalid task info: data missing"))
			return
		}

		instance := wfcore.NewWorkflowInstance(ti.WorkflowInstanceId, ti.WorkflowExecutionId)
		state, err := r.workflowClient.GetWorkflowInstanceState(ctx, instance)
		if err != nil {
			if errors.Is(err, wfbackend.ErrInstanceNotFound) {
				apgin.WriteError(gctx, nil, httperr.NotFound("task not found"))
				return
			}

			apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to load task", httperr.WithInternalErr(err)))
			return
		}

		var historyEvents []*wfhistory.Event
		if state == wfcore.WorkflowInstanceStateFinished {
			historyEvents, err = r.workflowClient.GetWorkflowInstanceHistory(ctx, instance, nil)
			// Retention can remove a finished execution between the two reads.
			// Both backends then return an empty history. Verify the execution
			// still exists before interpreting an absent failure as success.
			if err == nil && len(historyEvents) == 0 {
				_, err = r.workflowClient.GetWorkflowInstanceState(ctx, instance)
			}
			if err != nil {
				if errors.Is(err, wfbackend.ErrInstanceNotFound) {
					apgin.WriteError(gctx, nil, httperr.NotFound("task not found"))
					return
				}

				apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to load task", httperr.WithInternalErr(err)))
				return
			}
		}

		resp := WorkflowTaskInfoToJson(encryptedTaskInfo, ti, state)
		resp.Status.State = WorkflowTaskInfoStateFromHistory(state, historyEvents)
		apgin.APIJSON(gctx, http.StatusOK, resp)
		return
	}

	if ti.TrackedVia != tasks.TrackedViaAsynq {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("invalid task info: bad type"))
		return
	}

	if ti.AsynqQueue == "" || ti.AsynqId == "" {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("invalid task info: data missing"))
		return
	}

	ati, err := r.asynqInspector.GetTaskInfo(ti.AsynqQueue, ti.AsynqId)
	if err != nil {
		if errors.Is(err, asynq.ErrTaskNotFound) {
			apgin.WriteError(gctx, nil, httperr.NotFound("task not found"))
			return
		}

		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to load task", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, TaskInfoToJson(encryptedTaskInfo, ati))
}

func (r *TaskRoutes) Register(g gin.IRouter) {
	g.GET(
		"/tasks/:encryptedTaskInfo",
		r.auth.Required(),
		r.get,
	) // Not covered by permissions because of encrypted field-based permission checking
}

// NewTaskRoutes wires task polling to Asynq and the workflow history reader.
func NewTaskRoutes(
	cfg config.C,
	authService auth.A,
	encrypt encrypt.E,
	asynqInspector apasynq.Inspector,
	workflowClient apworkflows.TaskReader,
) *TaskRoutes {
	return &TaskRoutes{
		cfg:            cfg,
		auth:           authService,
		encrypt:        encrypt,
		asynqInspector: asynqInspector,
		workflowClient: workflowClient,
	}
}
