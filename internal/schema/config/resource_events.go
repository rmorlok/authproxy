package config

import (
	"time"

	"github.com/rmorlok/authproxy/internal/schema/common"
)

// DefaultResourceEventRetention is how long published resource events are
// kept when ResourceEvents.Retention is unset.
const DefaultResourceEventRetention = 7 * 24 * time.Hour

// ResourceEvents configures the resource event stream: the retained, ordered
// copy of published resource changes that host applications read.
type ResourceEvents struct {
	// Retention is how long an event is kept after it is published. A reader
	// that falls further behind than this has missed events and must
	// resynchronize. If unset, defaults to 7 days.
	Retention *HumanDuration `json:"retention,omitempty" yaml:"retention,omitempty"`
}

// GetRetentionOrDefault returns the configured retention, or
// DefaultResourceEventRetention when it is unset or the block is absent.
func (r *ResourceEvents) GetRetentionOrDefault() time.Duration {
	if r == nil || r.Retention == nil {
		return DefaultResourceEventRetention
	}

	return r.Retention.Duration
}

// Validate rejects a non-positive retention, which would purge events as soon
// as they are published.
func (r *ResourceEvents) Validate(vc *common.ValidationContext) error {
	if r == nil || r.Retention == nil {
		return nil
	}

	if r.Retention.Duration <= 0 {
		return vc.PushField("retention").NewError("retention must be positive")
	}

	return nil
}
