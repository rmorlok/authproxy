package core

import (
	"context"
	"sync"
)

// changeRecorder is a changePublisher for tests. It keeps every published
// change instead of queueing subscriber tasks, so tests assert what a write
// published rather than which subscribers it would reach.
type changeRecorder struct {
	mu      sync.Mutex
	changes []ResourceChange
}

// publish records c.
func (r *changeRecorder) publish(_ context.Context, c ResourceChange) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changes = append(r.changes, c)
}

// take returns the changes published since the last take, in order, and
// forgets them.
func (r *changeRecorder) take() []ResourceChange {
	r.mu.Lock()
	defer r.mu.Unlock()
	changes := r.changes
	r.changes = nil
	return changes
}

// recordPublishedChanges replaces s's change delivery with a recorder and
// returns it.
func recordPublishedChanges(s *service) *changeRecorder {
	r := &changeRecorder{}
	s.changes = r
	return r
}
