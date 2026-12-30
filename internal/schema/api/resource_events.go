package api

import (
	"time"

	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
)

// ResourceEventKind identifies one published change to a resource. It is
// unrelated to RequestEventKind, which records a proxied HTTP request.
const ResourceEventKind meta.Kind = "ResourceEvent"

// ResourceEventChange names an aspect of a resource that an event says
// changed. More names can be added, so readers must ignore unknown ones.
type ResourceEventChange string

const (
	// ResourceEventChangeCreated means the resource was created.
	ResourceEventChangeCreated ResourceEventChange = "created"

	// ResourceEventChangeState means its lifecycle state or status changed.
	ResourceEventChangeState ResourceEventChange = "state"

	// ResourceEventChangeLabels means its effective labels changed.
	ResourceEventChangeLabels ResourceEventChange = "labels"

	// ResourceEventChangeSpec means its user-editable definition changed.
	ResourceEventChangeSpec ResourceEventChange = "spec"

	// ResourceEventChangeDeleted means the resource was deleted.
	ResourceEventChangeDeleted ResourceEventChange = "deleted"

	// ResourceEventChangeAnnotations means its annotations changed.
	ResourceEventChangeAnnotations ResourceEventChange = "annotations"

	// ResourceEventChangeMembership means the set of ToolSets it is bound to
	// changed.
	ResourceEventChangeMembership ResourceEventChange = "membership"
)

// ResourceEventMetaJson is an event's position in the stream and its times.
type ResourceEventMetaJson struct {
	// Sequence is the event's position as a decimal string, so JavaScript
	// clients keep its precision. It is unique and increases along the stream,
	// which makes it the key for removing duplicates.
	Sequence string `json:"sequence" yaml:"sequence"`

	// OccurredAt is when the change was made.
	OccurredAt time.Time `json:"occurredAt" yaml:"occurredAt"`

	// PublishedAt is when the change was added to the stream.
	PublishedAt time.Time `json:"publishedAt" yaml:"publishedAt"`
}

// ResourceEventJson says that a resource changed and which aspects of it did.
// It never carries the resource's values; reading those takes the resource's
// own permission.
type ResourceEventJson struct {
	meta.TypeMeta `json:",inline" yaml:",inline"`
	Metadata      ResourceEventMetaJson `json:"metadata" yaml:"metadata"`

	// Resource is the resource that changed, which may no longer exist. A
	// namespace is identified by its path in ID, as in other references.
	Resource meta.ObjectReference `json:"resource" yaml:"resource"`

	// Changes lists what changed and is never empty.
	Changes []ResourceEventChange `json:"changes" yaml:"changes"`

	// Actor made the change. It is absent for background changes, such as label
	// propagation.
	Actor *meta.ObjectReference `json:"actor,omitempty" yaml:"actor,omitempty"`
}

// ResourceEventListMetaJson tells a reader where to resume.
type ResourceEventListMetaJson struct {
	// Continue resumes after everything this response covered, with the same
	// filters and in the same direction. It is always present, because the
	// stream has no end.
	Continue string `json:"continue" yaml:"continue"`

	// Head is the newest sequence in the stream when the request ran, as a
	// decimal string, whether or not the caller may see that event.
	Head string `json:"head" yaml:"head"`

	// CaughtUp reports whether Continue is at the end of the stream in the
	// direction being read: at Head, or at the oldest retained event when reading
	// newest first. While it is false there may be more events, even if this
	// response has none.
	CaughtUp bool `json:"caughtUp" yaml:"caughtUp"`

	// Permitted reports whether the caller's permissions cover any resource the
	// namespace and resourceId filters select. When it is false no event can
	// ever match, which an empty page alone doesn't show.
	Permitted bool `json:"permitted" yaml:"permitted"`
}

// ListResourceEventsResponseJson is one page of the event stream, in increasing
// sequence order unless the reader asked for the newest first.
type ListResourceEventsResponseJson struct {
	meta.TypeMeta `json:",inline" yaml:",inline"`
	Metadata      ResourceEventListMetaJson `json:"metadata" yaml:"metadata"`
	Items         []ResourceEventJson       `json:"items" yaml:"items"`
}

// NewListResourceEventsResponseJson builds a page from its events and where the
// reader stands after it.
func NewListResourceEventsResponseJson(
	items []ResourceEventJson,
	metadata ResourceEventListMetaJson,
) ListResourceEventsResponseJson {
	if items == nil {
		items = make([]ResourceEventJson, 0)
	}
	return ListResourceEventsResponseJson{
		TypeMeta: meta.NewTypeMeta(meta.Kind(string(ResourceEventKind) + "List")),
		Metadata: metadata,
		Items:    items,
	}
}

// ResourceEventsGoneResponseJson is the 410 body for a position that the
// retained stream no longer covers. The reader has missed events and must
// resynchronize before resuming.
type ResourceEventsGoneResponseJson struct {
	Error string `json:"error" yaml:"error"`

	// OldestSequence is the oldest event still retained, as a decimal string.
	// When none is, it is the sequence the next event will have.
	OldestSequence string `json:"oldestSequence" yaml:"oldestSequence"`
}
