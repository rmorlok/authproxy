package routes

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apasynq"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/config"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

type TaskMonitoringRoutes struct {
	cfg             config.C
	auth            auth.A
	inspector       apasynq.Inspector
	cursorEncryptor pagination.CursorEncryptor
}

func NewTaskMonitoringRoutes(
	cfg config.C,
	auth auth.A,
	inspector apasynq.Inspector,
	cursorEncryptor pagination.CursorEncryptor,
) *TaskMonitoringRoutes {
	return &TaskMonitoringRoutes{
		cfg:             cfg,
		auth:            auth,
		inspector:       inspector,
		cursorEncryptor: cursorEncryptor,
	}
}

func queueInfoToJson(qi *asynq.QueueInfo) *schemaapi.TaskQueueJson {
	return &schemaapi.TaskQueueJson{
		TypeMeta: meta.NewTypeMeta(schemaapi.TaskQueueKind),
		Metadata: meta.ObjectMeta{
			ID:        qi.Queue,
			UpdatedAt: util.UtcTimePointer(util.ToPtrNonZero(qi.Timestamp)),
		},
		Spec: schemaapi.TaskQueueSpecJson{},
		Status: schemaapi.TaskQueueStatusJson{
			MemoryUsage:    qi.MemoryUsage,
			LatencySeconds: qi.Latency.Seconds(),
			Size:           qi.Size,
			Groups:         qi.Groups,
			Pending:        qi.Pending,
			Active:         qi.Active,
			Scheduled:      qi.Scheduled,
			Retry:          qi.Retry,
			Archived:       qi.Archived,
			Completed:      qi.Completed,
			Aggregating:    qi.Aggregating,
			Processed:      qi.Processed,
			Failed:         qi.Failed,
			ProcessedTotal: qi.ProcessedTotal,
			FailedTotal:    qi.FailedTotal,
			Paused:         qi.Paused,
		},
	}
}

func taskInfoToJson(ti *asynq.TaskInfo) *schemaapi.TaskExecutionJson {
	payload := base64.StdEncoding.EncodeToString(ti.Payload)
	if json.Valid(ti.Payload) {
		payload = string(ti.Payload)
	}

	return &schemaapi.TaskExecutionJson{
		TypeMeta: meta.NewTypeMeta(schemaapi.TaskExecutionKind),
		Metadata: meta.ObjectMeta{ID: ti.ID},
		Spec: schemaapi.TaskExecutionSpecJson{
			Queue:    ti.Queue,
			Type:     ti.Type,
			Payload:  payload,
			MaxRetry: ti.MaxRetry,
			Group:    ti.Group,
		},
		Status: schemaapi.TaskExecutionStatusJson{
			State:         ti.State.String(),
			Retried:       ti.Retried,
			LastError:     ti.LastErr,
			LastFailedAt:  util.UtcTimePointer(util.ToPtrNonZero(ti.LastFailedAt)),
			NextProcessAt: util.UtcTimePointer(util.ToPtrNonZero(ti.NextProcessAt)),
			CompletedAt:   util.UtcTimePointer(util.ToPtrNonZero(ti.CompletedAt)),
			Orphaned:      ti.IsOrphaned,
		},
	}
}

func dailyStatsToJson(ds *asynq.DailyStats) schemaapi.TaskQueueDailyStatsJson {
	return schemaapi.TaskQueueDailyStatsJson{
		Date:      ds.Date.UTC().Format("2006-01-02"),
		Processed: ds.Processed,
		Failed:    ds.Failed,
	}
}

func workerInfoToJson(wi *asynq.WorkerInfo) schemaapi.TaskWorkerJson {
	return schemaapi.TaskWorkerJson{
		TaskID:    wi.TaskID,
		TaskType:  wi.TaskType,
		Queue:     wi.Queue,
		StartedAt: wi.Started.UTC(),
		Deadline:  wi.Deadline.UTC(),
	}
}

func serverInfoToJson(si *asynq.ServerInfo) *schemaapi.TaskServerJson {
	workers := make([]schemaapi.TaskWorkerJson, 0, len(si.ActiveWorkers))
	for _, w := range si.ActiveWorkers {
		workers = append(workers, workerInfoToJson(w))
	}
	return &schemaapi.TaskServerJson{
		TypeMeta: meta.NewTypeMeta(schemaapi.TaskServerKind),
		Metadata: meta.ObjectMeta{
			ID:        si.ID,
			CreatedAt: util.UtcTimePointer(util.ToPtrNonZero(si.Started)),
		},
		Spec: schemaapi.TaskServerSpecJson{
			Host:           si.Host,
			PID:            si.PID,
			Concurrency:    si.Concurrency,
			Queues:         si.Queues,
			StrictPriority: si.StrictPriority,
		},
		Status: schemaapi.TaskServerStatusJson{
			State:         si.Status,
			ActiveWorkers: workers,
		},
	}
}

func schedulerEntryToJson(se *asynq.SchedulerEntry) *schemaapi.TaskScheduleJson {
	return &schemaapi.TaskScheduleJson{
		TypeMeta: meta.NewTypeMeta(schemaapi.TaskScheduleKind),
		Metadata: meta.ObjectMeta{ID: se.ID},
		Spec: schemaapi.TaskScheduleSpecJson{
			Schedule: se.Spec,
			TaskType: se.Task.Type(),
		},
		Status: schemaapi.TaskScheduleStatusJson{
			NextRunAt:     se.Next.UTC(),
			PreviousRunAt: util.UtcTimePointer(util.ToPtrNonZero(se.Prev)),
		},
	}
}

type taskListCursor struct {
	Offset   int    `json:"offset"`
	PageSize int    `json:"pageSize"`
	Queue    string `json:"queue"`
	State    string `json:"state"`
}

// maxTaskListPageSize caps task list page sizes to match workflow monitoring
// and bound aligned sub-page reads when a continuation overrides limit.
const maxTaskListPageSize = 100

// taskPageRange is one aligned Asynq inspector page request covering Redis
// slots [(Page-1)*PageSize, Page*PageSize).
type taskPageRange struct {
	Page     int
	PageSize int
}

// taskAlignedPageRanges decomposes [offset, offset+count) into disjoint,
// aligned Asynq inspector pages without overlapping or slicing. Because Asynq
// silently omits undecodable tasks from returned pages, slicing an overlapping
// page by index can drop or hide neighbors whenever an earlier slot is corrupt.
// Aligned ranges avoid slicing: aligned requests yield 1 page, and unaligned
// requests use power-of-two steps dividing cur (bounded by <= 2*log2(count)).
func taskAlignedPageRanges(offset, count int) []taskPageRange {
	var ranges []taskPageRange
	cur := offset
	end := offset + count
	for cur < end {
		rem := end - cur
		var step int
		if cur == 0 || cur%rem == 0 {
			step = rem
		} else {
			step = cur & -cur
			for step > rem {
				step >>= 1
			}
		}
		ranges = append(ranges, taskPageRange{
			Page:     cur/step + 1,
			PageSize: step,
		})
		cur += step
	}
	return ranges
}

// listTasksPage fetches one Asynq inspector page for queue and state.
func (r *TaskMonitoringRoutes) listTasksPage(
	queue string,
	state string,
	page int,
	pageSize int,
) ([]*asynq.TaskInfo, error) {
	opts := []asynq.ListOption{asynq.Page(page), asynq.PageSize(pageSize)}
	switch state {
	case "pending":
		return r.inspector.ListPendingTasks(queue, opts...)
	case "active":
		return r.inspector.ListActiveTasks(queue, opts...)
	case "scheduled":
		return r.inspector.ListScheduledTasks(queue, opts...)
	case "retry":
		return r.inspector.ListRetryTasks(queue, opts...)
	case "archived":
		return r.inspector.ListArchivedTasks(queue, opts...)
	case "completed":
		return r.inspector.ListCompletedTasks(queue, opts...)
	default:
		return nil, nil
	}
}

// getTaskCountForState returns the total count of tasks for a given state from QueueInfo
func getTaskCountForState(qi *asynq.QueueInfo, state string) int {
	switch state {
	case "pending":
		return qi.Pending
	case "active":
		return qi.Active
	case "scheduled":
		return qi.Scheduled
	case "retry":
		return qi.Retry
	case "archived":
		return qi.Archived
	case "completed":
		return qi.Completed
	default:
		return 0
	}
}

// Handlers

func (r *TaskMonitoringRoutes) listQueues(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queues, err := r.inspector.Queues()
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to list queues", httperr.WithInternalErr(err)))
		return
	}

	items := make([]schemaapi.TaskQueueJson, 0, len(queues))
	for _, q := range queues {
		qi, err := r.inspector.GetQueueInfo(q)
		if err != nil {
			apgin.WriteError(gctx, nil, httperr.InternalServerErrorf("failed to get queue info for %s", q))
			return
		}
		items = append(items, *queueInfoToJson(qi))
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewListTaskQueuesResponseJson(items))
}

func (r *TaskMonitoringRoutes) getQueueInfo(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")
	if queue == "" {
		apgin.WriteError(gctx, nil, httperr.BadRequest("queue is required"))
		return
	}

	qi, err := r.inspector.GetQueueInfo(queue)
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to get queue info", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, queueInfoToJson(qi))
}

func (r *TaskMonitoringRoutes) getQueueHistory(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")
	if queue == "" {
		apgin.WriteError(gctx, nil, httperr.BadRequest("queue is required"))
		return
	}

	days := 30
	if daysStr := gctx.Query("days"); daysStr != "" {
		d, err := strconv.Atoi(daysStr)
		if err != nil || d < 1 {
			apgin.WriteError(gctx, nil, httperr.BadRequest("invalid days parameter"))
			return
		}
		days = d
	}

	stats, err := r.inspector.History(queue, days)
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to get queue history", httperr.WithInternalErr(err)))
		return
	}

	result := make([]schemaapi.TaskQueueDailyStatsJson, 0, len(stats))
	for _, s := range stats {
		result = append(result, dailyStatsToJson(s))
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.TaskQueueHistoryJson{
		TypeMeta: meta.NewTypeMeta(schemaapi.TaskQueueHistoryKind),
		Metadata: meta.ObjectMeta{ID: queue},
		Spec:     schemaapi.TaskQueueHistorySpecJson{Days: days},
		Status:   schemaapi.TaskQueueHistoryStatusJson{Items: result},
	})
}

func (r *TaskMonitoringRoutes) listTasksByState(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")
	state := gctx.Param("state")

	if queue == "" || state == "" {
		apgin.WriteError(gctx, nil, httperr.BadRequest("queue and state are required"))
		return
	}

	switch state {
	case "pending", "active", "scheduled", "retry", "archived", "completed":
		// valid
	default:
		apgin.WriteError(gctx, nil, httperr.BadRequestf("invalid state: %s", state))
		return
	}

	offset := 0
	savedPageSize := 30
	continueToken := gctx.Query("continue")

	if continueToken != "" {
		parsed, err := pagination.ParseCursor[taskListCursor](ctx, r.cursorEncryptor, continueToken)
		if err != nil {
			apgin.WriteError(gctx, nil, continueTokenError(err))
			return
		}
		offset = parsed.Offset
		savedPageSize = parsed.PageSize
		queue = parsed.Queue
		state = parsed.State
	}

	pageSize := savedPageSize
	if l := gctx.Query("limit"); l != "" {
		v, err := strconv.Atoi(l)
		if err != nil || v < 1 {
			apgin.WriteError(gctx, nil, httperr.BadRequest("invalid limit parameter"))
			return
		}
		pageSize = v
		if continueToken == "" {
			savedPageSize = pageSize
		}
	}

	if pageSize > maxTaskListPageSize {
		pageSize = maxTaskListPageSize
	}
	if savedPageSize > maxTaskListPageSize {
		savedPageSize = maxTaskListPageSize
	}

	// Read [offset, offset+pageSize) using disjoint aligned Asynq pages so
	// undecodable tasks silently skipped by Asynq cannot drop neighbors.
	var tasks []*asynq.TaskInfo
	for _, pr := range taskAlignedPageRanges(offset, pageSize) {
		batch, err := r.listTasksPage(queue, state, pr.Page, pr.PageSize)
		if err != nil {
			apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to list tasks", httperr.WithInternalErr(err)))
			return
		}
		tasks = append(tasks, batch...)
	}

	items := make([]schemaapi.TaskExecutionJson, 0, len(tasks))
	for _, t := range tasks {
		items = append(items, *taskInfoToJson(t))
	}

	// Advance by the requested slot range rather than len(tasks): Asynq
	// silently omits undecodable tasks while QueueInfo still counts them, so
	// advancing by len(tasks) could loop forever on a corrupt slot. Preserve
	// savedPageSize in the next token so omitting limit later defaults back to
	// the original page size.
	var cursor string
	nextOffset := offset + pageSize
	qi, qiErr := r.inspector.GetQueueInfo(queue)
	if qiErr == nil {
		total := getTaskCountForState(qi, state)
		if nextOffset < total {
			nextCursor := taskListCursor{
				Offset:   nextOffset,
				PageSize: savedPageSize,
				Queue:    queue,
				State:    state,
			}
			var err error
			cursor, err = pagination.MakeCursor(ctx, r.cursorEncryptor, &nextCursor)
			if err != nil {
				apgin.WriteError(gctx, nil, httperr.InternalServerError(httperr.WithInternalErr(err)))
				return
			}
		}
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewListTaskExecutionsResponseJson(items, cursor))
}

func (r *TaskMonitoringRoutes) getTask(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")
	taskId := gctx.Param("taskId")

	if queue == "" || taskId == "" {
		apgin.WriteError(gctx, nil, httperr.BadRequest("queue and task_id are required"))
		return
	}

	ti, err := r.inspector.GetTaskInfo(queue, taskId)
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to get task info", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, taskInfoToJson(ti))
}

func (r *TaskMonitoringRoutes) listServers(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	servers, err := r.inspector.Servers()
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to list servers", httperr.WithInternalErr(err)))
		return
	}

	items := make([]schemaapi.TaskServerJson, 0, len(servers))
	for _, s := range servers {
		items = append(items, *serverInfoToJson(s))
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewListTaskServersResponseJson(items))
}

func (r *TaskMonitoringRoutes) listSchedulerEntries(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	entries, err := r.inspector.SchedulerEntries()
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to list scheduler entries", httperr.WithInternalErr(err)))
		return
	}

	items := make([]schemaapi.TaskScheduleJson, 0, len(entries))
	for _, e := range entries {
		items = append(items, *schedulerEntryToJson(e))
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewListTaskSchedulesResponseJson(items))
}

func (r *TaskMonitoringRoutes) runTask(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")
	taskId := gctx.Param("taskId")

	if err := r.inspector.RunTask(queue, taskId); err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to run task", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewTaskExecutionActionResponse(
		schemaapi.TaskExecutionRunActionKind, queue, taskId,
	))
}

func (r *TaskMonitoringRoutes) archiveTask(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")
	taskId := gctx.Param("taskId")

	if err := r.inspector.ArchiveTask(queue, taskId); err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to archive task", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewTaskExecutionActionResponse(
		schemaapi.TaskExecutionArchiveActionKind, queue, taskId,
	))
}

func (r *TaskMonitoringRoutes) cancelTask(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	taskId := gctx.Param("taskId")

	if err := r.inspector.CancelProcessing(taskId); err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to cancel task", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewTaskExecutionActionResponse(
		schemaapi.TaskExecutionCancelActionKind, gctx.Param("queue"), taskId,
	))
}

func (r *TaskMonitoringRoutes) deleteTask(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")
	taskId := gctx.Param("taskId")

	if err := r.inspector.DeleteTask(queue, taskId); err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to delete task", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewTaskExecutionActionResponse(
		schemaapi.TaskExecutionDeleteActionKind, queue, taskId,
	))
}

func (r *TaskMonitoringRoutes) pauseQueue(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")

	if err := r.inspector.PauseQueue(queue); err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to pause queue", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewTaskQueueActionResponse(
		schemaapi.TaskQueuePauseActionKind, queue, "", 1,
	))
}

func (r *TaskMonitoringRoutes) unpauseQueue(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")

	if err := r.inspector.UnpauseQueue(queue); err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to unpause queue", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewTaskQueueActionResponse(
		schemaapi.TaskQueueUnpauseActionKind, queue, "", 1,
	))
}

func (r *TaskMonitoringRoutes) runAllArchivedTasks(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")

	count, err := r.inspector.RunAllArchivedTasks(queue)
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to run all archived tasks", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewTaskQueueActionResponse(
		schemaapi.TaskQueueRunAllActionKind, queue, "archived", count,
	))
}

func (r *TaskMonitoringRoutes) runAllRetryTasks(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")

	count, err := r.inspector.RunAllRetryTasks(queue)
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to run all retry tasks", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewTaskQueueActionResponse(
		schemaapi.TaskQueueRunAllActionKind, queue, "retry", count,
	))
}

func (r *TaskMonitoringRoutes) deleteAllArchivedTasks(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")

	count, err := r.inspector.DeleteAllArchivedTasks(queue)
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to delete all archived tasks", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewTaskQueueActionResponse(
		schemaapi.TaskQueueDeleteAllActionKind, queue, "archived", count,
	))
}

func (r *TaskMonitoringRoutes) deleteAllCompletedTasks(gctx *gin.Context) {
	val := auth.MustGetValidatorFromGinContext(gctx)
	val.MarkValidated()

	queue := gctx.Param("queue")

	count, err := r.inspector.DeleteAllCompletedTasks(queue)
	if err != nil {
		apgin.WriteError(gctx, nil, httperr.InternalServerErrorMsg("failed to delete all completed tasks", httperr.WithInternalErr(err)))
		return
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewTaskQueueActionResponse(
		schemaapi.TaskQueueDeleteAllActionKind, queue, "completed", count,
	))
}

// Register registers all task monitoring routes
func (r *TaskMonitoringRoutes) Register(g gin.IRouter) {
	// Read-only list endpoints
	g.GET(
		"/task-monitoring/queues",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("list").
			Build(),
		r.listQueues,
	)
	g.GET(
		"/task-monitoring/queues/:queue",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("get").
			Build(),
		r.getQueueInfo,
	)
	g.GET(
		"/task-monitoring/queues/:queue/history",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("get").
			Build(),
		r.getQueueHistory,
	)
	g.GET(
		"/task-monitoring/queues/:queue/tasks/:state",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("list").
			Build(),
		r.listTasksByState,
	)
	g.GET(
		"/task-monitoring/queues/:queue/tasks/:state/:taskId",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("get").
			Build(),
		r.getTask,
	)
	g.GET(
		"/task-monitoring/servers",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("list").
			Build(),
		r.listServers,
	)
	g.GET(
		"/task-monitoring/scheduler-entries",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("list").
			Build(),
		r.listSchedulerEntries,
	)

	// Mutating manage endpoints
	g.POST(
		"/task-monitoring/queues/:queue/tasks/:taskId/_run",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("manage").
			Build(),
		r.runTask,
	)
	g.POST(
		"/task-monitoring/queues/:queue/tasks/:taskId/_archive",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("manage").
			Build(),
		r.archiveTask,
	)
	g.POST(
		"/task-monitoring/queues/:queue/tasks/:taskId/_cancel",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("manage").
			Build(),
		r.cancelTask,
	)
	g.DELETE(
		"/task-monitoring/queues/:queue/tasks/:taskId",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("manage").
			Build(),
		r.deleteTask,
	)
	g.POST(
		"/task-monitoring/queues/:queue/_pause",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("manage").
			Build(),
		r.pauseQueue,
	)
	g.POST(
		"/task-monitoring/queues/:queue/_unpause",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("manage").
			Build(),
		r.unpauseQueue,
	)
	g.POST(
		"/task-monitoring/queues/:queue/archived/_runAll",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("manage").
			Build(),
		r.runAllArchivedTasks,
	)
	g.POST(
		"/task-monitoring/queues/:queue/retry/_runAll",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("manage").
			Build(),
		r.runAllRetryTasks,
	)
	g.DELETE(
		"/task-monitoring/queues/:queue/archived",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("manage").
			Build(),
		r.deleteAllArchivedTasks,
	)
	g.DELETE(
		"/task-monitoring/queues/:queue/completed",
		r.auth.NewRequiredBuilder().
			ForResource("task_monitoring").
			ForVerb("manage").
			Build(),
		r.deleteAllCompletedTasks,
	)
}
