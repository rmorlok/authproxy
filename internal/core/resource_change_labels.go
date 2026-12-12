package core

import (
	"context"
	"fmt"

	"github.com/hibiken/asynq"
)

const (
	// namespaceLabelsSubscriberName is the namespace label subscriber's stable
	// task name. Renaming it strands queued tasks.
	namespaceLabelsSubscriberName = "namespace_labels"

	// connectorLabelsSubscriberName is the connector label subscriber's stable
	// task name. Renaming it strands queued tasks.
	connectorLabelsSubscriberName = "connector_labels"
)

// namespaceLabelsChangeSubscriber carries a namespace's labels forward to the
// resources it contains. A namespace labels change refreshes the materialized
// apxy/ns/* labels of every resource directly in the namespace and recomputes
// its direct child namespaces. Each child whose labels change records a change
// of its own, so the walk continues one level per task, and each resource that
// changes records a change for its own subscribers.
//
// It has no sweep: the daily carry-forward consistency check in
// internal/database/tasks repairs any drift that changes didn't reach.
type namespaceLabelsChangeSubscriber struct {
	s *service
}

var _ ChangeSubscriber = (*namespaceLabelsChangeSubscriber)(nil)

// Name returns the subscriber's stable task name.
func (n *namespaceLabelsChangeSubscriber) Name() string {
	return namespaceLabelsSubscriberName
}

// Interested reports whether c changed a namespace's effective labels.
func (n *namespaceLabelsChangeSubscriber) Interested(c ResourceChange) bool {
	return c.Kind == ResourceKindNamespace && c.Aspects&AspectLabels != 0
}

// Handle refreshes one level of the namespace's descendants from its current
// labels. A namespace change carries its own path in Namespace.
func (n *namespaceLabelsChangeSubscriber) Handle(ctx context.Context, c ResourceChange) error {
	if c.Namespace == "" {
		return fmt.Errorf("namespace labels subscriber: namespace path not specified: %w", asynq.SkipRetry)
	}

	return n.s.db.RefreshNamespaceLabelsCarryForwardLevel(ctx, c.Namespace)
}

// connectorLabelsChangeSubscriber carries a connector's labels forward to the
// connections that use it. A connector labels change refreshes the
// materialized apxy/cxr/* labels of every connection pointing at the logical
// connector, across all of its generations. Each connection that changes
// records a change for its own subscribers, such as ToolSets.
//
// Like the namespace subscriber, it relies on the daily carry-forward
// consistency check rather than a sweep of its own.
type connectorLabelsChangeSubscriber struct {
	s *service
}

var _ ChangeSubscriber = (*connectorLabelsChangeSubscriber)(nil)

// Name returns the subscriber's stable task name.
func (c *connectorLabelsChangeSubscriber) Name() string {
	return connectorLabelsSubscriberName
}

// Interested reports whether change changed a connector's effective labels.
func (c *connectorLabelsChangeSubscriber) Interested(change ResourceChange) bool {
	return change.Kind == ResourceKindConnector && change.Aspects&AspectLabels != 0
}

// Handle refreshes every connection of the changed connector from its current
// labels.
func (c *connectorLabelsChangeSubscriber) Handle(ctx context.Context, change ResourceChange) error {
	if change.ResourceId.IsNil() {
		return fmt.Errorf("connector labels subscriber: connector id not specified: %w", asynq.SkipRetry)
	}

	return c.s.db.RefreshConnectionsForConnector(ctx, change.ResourceId)
}
