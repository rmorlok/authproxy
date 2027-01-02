package workflows

import (
	"context"
	"errors"
	"fmt"

	"github.com/cschleiden/go-workflows/backend"
	"github.com/cschleiden/go-workflows/backend/converter"
	"github.com/cschleiden/go-workflows/backend/payload"
	"github.com/cschleiden/go-workflows/client"
	wflib "github.com/cschleiden/go-workflows/workflow"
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

	// ObserveOnly makes StartOrObserveWorkflowInstance skip creation and look
	// up the active execution by InstanceID. It returns backend.ErrInstanceNotFound
	// if none is active and ErrWorkflowTargetMismatch if the workflow name,
	// queue or original target does not match.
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
	if r == nil || r.client == nil || r.backend == nil {
		return nil, errors.New("workflow runtime is required")
	}
	if start.InstanceID == "" || start.Name == "" || start.matches == nil {
		return nil, errors.New("workflow instance ID, name and target check are required")
	}
	if !start.ObserveOnly {
		// Only a duplicate start allows recovery. Propagate any other failure.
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
	active, err := r.client.GetActiveWorkflowInstance(ctx, start.InstanceID)
	if errors.Is(err, backend.ErrInvalidWorkflowStart) {
		return nil, ErrWorkflowTargetMismatch
	}
	if err != nil {
		return nil, err
	}
	if active.Name != start.Name || active.Queue != DefaultQueue || len(active.Inputs) != 1 {
		return nil, ErrWorkflowTargetMismatch
	}
	match, err := start.matches(r.backend.Options().Converter, active.Inputs[0])
	if err != nil {
		return nil, err
	}
	if !match {
		return nil, ErrWorkflowTargetMismatch
	}
	return active.Instance, nil
}
