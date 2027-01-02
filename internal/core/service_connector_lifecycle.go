package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httperr"
	"github.com/rmorlok/authproxy/internal/tasks"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
)

// DisconnectConnectorConnections starts or joins the connector's disconnect
// workflow. It leaves the state of the connector intact.
func (s *service) DisconnectConnectorConnections(
	ctx context.Context,
	id apid.ID,
	opts iface.ConnectorLifecycleOptions,
) (*tasks.TaskInfo, error) {
	if id == apid.Nil {
		return nil, httperr.BadRequest("connector id is required")
	}
	return s.startOrObserveWorkflowTask(
		ctx,
		disconnectConnectorConnectionsStart(id, opts),
	)
}

// ArchiveConnector archives a connector. First it disconnects all connections for the
// connector and then it archives the connector.
func (s *service) ArchiveConnector(
	ctx context.Context,
	id apid.ID,
	opts iface.ConnectorLifecycleOptions,
) (*tasks.TaskInfo, error) {
	if id == apid.Nil {
		return nil, httperr.BadRequest("connector id is required")
	}
	if s.wc == nil {
		return nil, fmt.Errorf("workflow client is not configured")
	}

	instance, err := s.startArchiveConnectorWorkflow(ctx, id, opts)
	if err != nil {
		return nil, err
	}

	return tasks.FromWorkflowInstance(
		instance,
		WorkflowNameArchiveConnectorV1,
		string(apworkflows.DefaultQueue),
	), nil
}

// DestroyConnector submits an authorized request without changing the
// connector. The first workflow activity closes admission. Queue time and
// retries count against the deadline of the winning start.
func (s *service) DestroyConnector(
	ctx context.Context,
	id apid.ID,
	opts iface.ConnectorLifecycleOptions,
) (*tasks.TaskInfo, error) {
	if !id.HasPrefix(apid.PrefixConnector) {
		return nil, httperr.BadRequest("a logical connector id is required")
	}
	if opts.Timeout < 0 {
		return nil, httperr.BadRequest("connector destroy timeout must be positive")
	}
	if opts.Timeout == 0 {
		opts.Timeout = 10 * time.Minute
	}
	if s.wc == nil {
		return nil, errors.New("workflow client is not configured")
	}

	// Read the logical state even for draft-only and archived connectors,
	// which have no primary generation.
	connector, err := s.db.NewestConnectorGenerationForId(ctx, id)
	if errors.Is(err, database.ErrNotFound) {
		return nil, httperr.NotFound("connector not found", httperr.WithInternalErr(err))
	}
	if err != nil {
		return nil, err
	}

	start := destroyConnectorStart(
		id,
		apctx.GetClock(ctx).Now().Add(opts.Timeout),
	)
	switch connector.State {
	case database.ConnectorStateDraft,
		database.ConnectorStateActive,
		database.ConnectorStateArchived:
	case database.ConnectorStateDestroying:
		// A retry may recover the active destroy task with its original
		// deadline. If that execution is gone, return a conflict without
		// starting another destroy with a fresh deadline.
		start.ObserveOnly = true
	default:
		return nil, httperr.Conflict("connector cannot be destroyed in its current state")
	}

	return s.startOrObserveWorkflowTask(ctx, start)
}

// destroyConnectorStart identifies a destroy by logical connector ID. A retry
// with a different deadline reuses the original input stored by the backend.
func destroyConnectorStart(id apid.ID, deadline time.Time) apworkflows.WorkflowStart {
	return apworkflows.NewWorkflowStart(
		destroyConnectorWorkflowInstanceID(id),
		WorkflowNameDestroyConnectorV1,
		destroyConnectorWorkflowInputV1{
			ConnectorID: id,
			Deadline:    deadline,
		},
		func(original, requested destroyConnectorWorkflowInputV1) bool {
			return original.ConnectorID == requested.ConnectorID
		},
	)
}

// destroyConnectorWorkflowInstanceID is shared by direct and namespace starts.
func destroyConnectorWorkflowInstanceID(id apid.ID) string {
	return fmt.Sprintf("%s:%s", WorkflowNameDestroyConnectorV1, id)
}
