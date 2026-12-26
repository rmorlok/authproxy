package routes

import (
	"context"
	"sync"
	"time"

	"github.com/rmorlok/authproxy/internal/apredis"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httperr"
)

const (
	// resourceEventMaxWait is the longest a request can wait for new events. It
	// stays under the 60 second idle timeout common to load balancers.
	resourceEventMaxWait = 30 * time.Second

	// resourceEventPollInterval is how often a waiting request checks for new
	// events by itself, which bounds the delay a lost notification causes.
	resourceEventPollInterval = time.Second
)

// resourceEventNotifier wakes this process's waiting requests when the relay
// publishes resource events. All of them share one Redis subscription, opened
// when the first request waits. A notification is only a hint to read again:
// without Redis, or when a message is lost, requests rely on polling.
type resourceEventNotifier struct {
	redis apredis.Client

	// subscribe starts the subscription at most once.
	subscribe sync.Once

	// stopped is closed when the server shuts down. It ends every wait and the
	// subscription.
	stopped  chan struct{}
	stopOnce sync.Once

	// next is closed, and replaced, on each notification. mu guards the field.
	mu   sync.Mutex
	next chan struct{}
}

// newResourceEventNotifier builds a notifier. redis can be nil, in which case
// it never notifies.
func newResourceEventNotifier(redis apredis.Client) *resourceEventNotifier {
	return &resourceEventNotifier{
		redis:   redis,
		stopped: make(chan struct{}),
		next:    make(chan struct{}),
	}
}

// published returns a channel that is closed at the next notification. Get it
// before checking for events: a publish after the check then still closes it.
func (n *resourceEventNotifier) published() <-chan struct{} {
	n.subscribe.Do(func() {
		if n.redis != nil {
			go n.listen()
		}
	})

	n.mu.Lock()
	defer n.mu.Unlock()
	return n.next
}

// listen passes on notifications from Redis until the notifier stops. The
// client reconnects by itself when the connection drops.
func (n *resourceEventNotifier) listen() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pubsub := n.redis.Subscribe(ctx, iface.ResourceEventsPublishedChannel)
	defer pubsub.Close()

	messages := pubsub.Channel()
	for {
		select {
		case <-n.stopped:
			return
		case _, ok := <-messages:
			if !ok {
				return
			}
			n.notify()
		}
	}
}

// notify wakes every request waiting on the current channel.
func (n *resourceEventNotifier) notify() {
	n.mu.Lock()
	defer n.mu.Unlock()
	close(n.next)
	n.next = make(chan struct{})
}

// stop ends every wait, now and later. It can be called more than once.
func (n *resourceEventNotifier) stop() {
	n.stopOnce.Do(func() { close(n.stopped) })
}

// parseResourceEventWait returns how long a request asked to wait, or 0 when
// it didn't.
func parseResourceEventWait(value *string) (time.Duration, *httperr.Error) {
	if value == nil {
		return 0, nil
	}

	wait, err := time.ParseDuration(*value)
	if err != nil || wait < 0 || wait > resourceEventMaxWait {
		return 0, httperr.BadRequestf("wait must be a duration between 0s and %s, such as 30s", resourceEventMaxWait)
	}

	return wait, nil
}

// awaitPublish blocks until the stream's head is no longer head, and returns
// the new bounds. It returns nil bounds when the wait ends first: expired
// fires, the client goes away, or the server shuts down. An ended wait takes
// priority over a moved head, so a stream that never goes quiet can't keep a
// request open. No database connection is held while it blocks.
func (r *ResourceEventsRoutes) awaitPublish(
	ctx context.Context,
	head int64,
	expired <-chan time.Time,
) (*database.ResourceEventBounds, error) {
	poll := time.NewTicker(r.pollInterval)
	defer poll.Stop()

	for {
		// The channel is taken before the head is read, so an event published
		// in between isn't missed.
		published := r.notifier.published()
		bounds, err := r.db.GetResourceEventBounds(ctx)
		if ctx.Err() != nil {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}

		// Checked before the head, which can have moved on every call.
		select {
		case <-expired:
			return nil, nil
		case <-r.notifier.stopped:
			return nil, nil
		default:
		}
		if bounds.Head != head {
			return bounds, nil
		}

		select {
		case <-published:
		case <-poll.C:
		case <-expired:
			return nil, nil
		case <-ctx.Done():
			return nil, nil
		case <-r.notifier.stopped:
			return nil, nil
		}
	}
}
