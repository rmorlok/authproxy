package database

import (
	"github.com/rmorlok/authproxy/internal/apid"
)

// newConnectionChange builds the outbox record for one connection. A
// connection's namespace is stored on its row, so writers always have it
// without an extra read.
func newConnectionChange(
	id apid.ID,
	namespace string,
	aspects ResourceChangeAspects,
) ResourceChangeRecord {
	return ResourceChangeRecord{
		Kind:       ResourceChangeKindConnection,
		ResourceId: id,
		Namespace:  namespace,
		Aspects:    aspects,
	}
}

// connectionChangeTarget names a connection for updateOneAndRecord, which
// records aspects with the namespace the update returns.
func connectionChangeTarget(
	id apid.ID,
	aspects ResourceChangeAspects,
) resourceChangeTarget {
	return resourceChangeTarget{
		Kind:            ResourceChangeKindConnection,
		ResourceId:      id,
		NamespaceColumn: "namespace",
		Aspects:         aspects,
	}
}

// recordConnection records aspects for one connection in the recorder's
// transaction.
func (r *resourceChangeRecorder) recordConnection(
	id apid.ID,
	namespace string,
	aspects ResourceChangeAspects,
) error {
	return r.Record(newConnectionChange(id, namespace, aspects))
}

// recordConnectionLabels records a labels change for one connection only when
// its effective labels differ between before and after. Effective labels
// include the carried-forward and implicit apxy/ labels, because subscribers
// such as ToolSet selectors can match on them. A write that leaves the labels
// as they were records nothing.
func (r *resourceChangeRecorder) recordConnectionLabels(
	id apid.ID,
	namespace string,
	before, after Labels,
) error {
	if labelsEqual(before, after) {
		return nil
	}

	return r.recordConnection(id, namespace, ResourceChangeAspectLabels)
}
