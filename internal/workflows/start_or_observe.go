package workflows

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/cschleiden/go-workflows/backend"
	"github.com/cschleiden/go-workflows/backend/converter"
	"github.com/cschleiden/go-workflows/backend/history"
	"github.com/cschleiden/go-workflows/backend/payload"
	"github.com/cschleiden/go-workflows/client"
	wfcore "github.com/cschleiden/go-workflows/core"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/rmorlok/authproxy/internal/schema/config"
)

// ErrWorkflowTargetMismatch means the active instance ID cannot be tied
// unambiguously to the requested workflow and original resource.
var ErrWorkflowTargetMismatch = errors.New("active workflow target does not match")

// WorkflowStart describes a single-input workflow on the default queue.
// Construct it with NewWorkflowStart after authorizing the current request.
type WorkflowStart struct {
	InstanceID string
	Name       string
	input      any
	// ObserveOnly prevents a retry from starting fresh work when the resource
	// is already being destroyed and no active execution can be recovered.
	ObserveOnly bool
	matches     func(converter.Converter, payload.Payload) (bool, error)
}

// NewWorkflowStart binds a typed identity check to the proposed input.
// Compare the original resource identity (including creation time for reusable
// paths), excluding caller-specific grants, timeout and other operation options.
func NewWorkflowStart[T any](
	instanceID, name string,
	input T,
	sameTarget func(original, requested T) bool,
) WorkflowStart {
	start := WorkflowStart{InstanceID: instanceID, Name: name, input: input}
	if sameTarget != nil {
		start.matches = func(c converter.Converter, data payload.Payload) (bool, error) {
			var original T
			if err := c.From(data, &original); err != nil {
				return false, fmt.Errorf("decode original workflow input: %w", err)
			}
			return sameTarget(original, input), nil
		}
	}
	return start
}

// Input returns the proposed input. A join keeps the original execution's input.
func (s WorkflowStart) Input() any {
	return s.input
}

// StartOrObserveWorkflowInstance starts a new execution or returns the active
// one without changing its input or deadline. A caller that loses the response
// can repeat the authorized request, even before a worker picks up the start.
func (r *Runtime) StartOrObserveWorkflowInstance(ctx context.Context, start WorkflowStart) (*wflib.Instance, error) {
	if r == nil || r.client == nil || r.db == nil {
		return nil, errors.New("workflow runtime is required")
	}
	if start.InstanceID == "" || start.Name == "" || start.matches == nil {
		return nil, errors.New("workflow instance ID, name and target check are required")
	}
	if !start.ObserveOnly {
		// The backend's active check and the unique index arbitrate concurrent
		// starts across processes. Never turn an unrelated failure into success.
		instance, err := r.CreateWorkflowInstance(ctx, client.WorkflowInstanceOptions{
			InstanceID: start.InstanceID,
			Queue:      DefaultQueue,
		}, start.Name, start.input)
		if !errors.Is(err, backend.ErrInstanceAlreadyExists) {
			return instance, err
		}
	}

	// If the winner finished during the race, require a fresh admission
	// decision before starting another execution.
	instance, original, err := r.activeWorkflowStart(ctx, start.InstanceID)
	if err != nil {
		return nil, err
	}
	if original.Name != start.Name || len(original.Inputs) != 1 {
		return nil, ErrWorkflowTargetMismatch
	}
	match, err := start.matches(r.backend.Options().Converter, original.Inputs[0])
	if err != nil {
		return nil, err
	}
	if !match {
		return nil, ErrWorkflowTargetMismatch
	}
	return instance, nil
}

// activeWorkflowStart reads the active execution and its original start event
// in one snapshot. The first worker transaction moves that event from pending
// into history. Reading either table alone would miss one side of the handoff.
func (r *Runtime) activeWorkflowStart(
	ctx context.Context, id string,
) (*wflib.Instance, *history.ExecutionStartedAttributes, error) {
	instanceKey, eventKey := "instance_id", "event_id"
	if r.provider == config.DatabaseProviderSqlite {
		instanceKey, eventKey = "id", "id"
	}
	// Count before joining the events. A PostgreSQL installation predating the
	// unique index may have multiple active executions for one instance ID.
	query := fmt.Sprintf(`
		WITH active AS (
			SELECT execution_id, queue, COUNT(*) OVER () AS active_count
			FROM workflows_instances
			WHERE %[1]s = $1 AND state = $2
		), starts AS (
			SELECT execution_id, %[2]s AS event_id FROM workflows_pending_events JOIN active USING (execution_id)
			WHERE instance_id = $1 AND event_type = $3
			UNION ALL
			SELECT execution_id, %[2]s AS event_id FROM workflows_history JOIN active USING (execution_id)
			WHERE instance_id = $1 AND event_type = $3
		)
		SELECT i.execution_id, i.queue, i.active_count, a.data
		FROM active i
		LEFT JOIN starts s ON s.execution_id = i.execution_id
		LEFT JOIN workflows_attributes a
		  ON a.instance_id = $1 AND a.execution_id = i.execution_id AND a.%[2]s = s.event_id`,
		instanceKey, eventKey)
	var executionID string
	var queue wfcore.Queue
	var activeCount int
	var data []byte
	err := r.db.QueryRowContext(ctx, query, id, wfcore.WorkflowInstanceStateActive,
		history.EventType_WorkflowExecutionStarted).Scan(&executionID, &queue, &activeCount, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, backend.ErrInstanceNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read active workflow start: %w", err)
	}
	if activeCount != 1 || queue != DefaultQueue || len(data) == 0 {
		return nil, nil, ErrWorkflowTargetMismatch
	}
	attrs, err := history.DeserializeAttributes(history.EventType_WorkflowExecutionStarted, data)
	if err != nil {
		return nil, nil, fmt.Errorf("decode workflow start: %w", err)
	}
	original, ok := attrs.(*history.ExecutionStartedAttributes)
	if !ok || original == nil {
		return nil, nil, ErrWorkflowTargetMismatch
	}
	return wfcore.NewWorkflowInstance(id, executionID), original, nil
}
