package openapi

import (
	"time"

	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
)

// ResourceEventMetaJson documents an event's position and times.
type ResourceEventMetaJson struct {
	Sequence    string    `json:"sequence" binding:"required" example:"12457"`
	OccurredAt  time.Time `json:"occurredAt" binding:"required"`
	PublishedAt time.Time `json:"publishedAt" binding:"required"`
}

// ResourceEventJson documents one published resource change.
//
//	@Description	A change to a resource: which resource, which aspects of it, and who made the change. It never carries the resource's values.
type ResourceEventJson struct {
	APIVersion string                `json:"apiVersion" binding:"required" enums:"authproxy.net/v1alpha1" example:"authproxy.net/v1alpha1"`
	Kind       string                `json:"kind" binding:"required" enums:"ResourceEvent" example:"ResourceEvent"`
	Metadata   ResourceEventMetaJson `json:"metadata" binding:"required"`
	Resource   meta.ObjectReference  `json:"resource" binding:"required"`
	Changes    []string              `json:"changes" binding:"required" example:"created,labels"`
	Actor      *meta.ObjectReference `json:"actor,omitempty"`
}

// ResourceEventListMetaJson documents where a reader resumes.
type ResourceEventListMetaJson struct {
	Continue string `json:"continue" binding:"required"`
	Head     string `json:"head" binding:"required" example:"12502"`
	CaughtUp bool   `json:"caughtUp" binding:"required"`

	// Permitted is false when the caller's permissions cover none of the
	// resources the namespace and resourceId filters select.
	Permitted bool `json:"permitted" binding:"required"`
}

// ListResourceEventsResponseJson documents one page of the event stream.
//
//	@Description	Page of the resource event stream, in increasing sequence order, or decreasing when requested with before
type ListResourceEventsResponseJson struct {
	APIVersion string                    `json:"apiVersion" binding:"required" enums:"authproxy.net/v1alpha1" example:"authproxy.net/v1alpha1"`
	Kind       string                    `json:"kind" binding:"required" enums:"ResourceEventList" example:"ResourceEventList"`
	Metadata   ResourceEventListMetaJson `json:"metadata" binding:"required"`
	Items      []ResourceEventJson       `json:"items" binding:"required"`
}

// ResourceEventsGoneResponseJson documents the 410 body for a position the
// retained stream no longer covers.
type ResourceEventsGoneResponseJson struct {
	Error          string `json:"error" binding:"required"`
	OldestSequence string `json:"oldestSequence" binding:"required" example:"9001"`
}
