package core

import (
	"context"
	"errors"

	"github.com/cschleiden/go-workflows/backend"
	"github.com/rmorlok/authproxy/internal/httperr"
	"github.com/rmorlok/authproxy/internal/tasks"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
)

// startOrObserveWorkflowTask returns a fresh task reference for one execution.
// The caller must authorize the target on every attempt. The route binds the
// result to its current actor before encrypting it, including on a retry.
func (s *service) startOrObserveWorkflowTask(
	ctx context.Context,
	start apworkflows.WorkflowStart,
) (*tasks.TaskInfo, error) {
	if s.wc == nil {
		return nil, errors.New("workflow client is not configured")
	}

	instance, err := s.wc.StartOrObserveWorkflowInstance(ctx, start)
	if errors.Is(err, apworkflows.ErrWorkflowTargetMismatch) ||
		errors.Is(err, backend.ErrInstanceNotFound) {
		return nil, httperr.Conflict("no matching active workflow for this resource", httperr.WithInternalErr(err))
	}
	if err != nil {
		return nil, err
	}

	return tasks.FromWorkflowInstance(
		instance,
		start.Name,
		string(apworkflows.DefaultQueue),
	), nil
}
