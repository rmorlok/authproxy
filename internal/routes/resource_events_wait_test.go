package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	authservice "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/core/iface"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/stretchr/testify/require"
)

// waitTestTimeout is how long a test allows for something that should happen
// promptly. It is well under the longest wait, so expiry can't be mistaken for
// a wake-up.
const waitTestTimeout = 10 * time.Second

// start calls the route in the background with access to every event, and
// returns a channel that receives its response.
func (s *resourceEventsSetup) start(ctx context.Context, query url.Values) <-chan *httptest.ResponseRecorder {
	s.t.Helper()
	bearer, err := s.authUtil.GenerateScopedBearerToken(s.t.Context(), "event-reader", "root", []aschema.Permission{eventPermission("root.**")}, nil)
	require.NoError(s.t, err)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/resource-events?"+query.Encode(), nil)
	req.Header.Set(authservice.JwtHeaderKey, authservice.JwtBearerHeaderVal(bearer))

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, req)
		done <- w
	}()
	return done
}

// requireWaiting requires that a started request has begun to wait: it has
// chosen its position and subscribed, and has not responded.
func (s *resourceEventsSetup) requireWaiting(done <-chan *httptest.ResponseRecorder) {
	s.t.Helper()
	require.Eventually(s.t, func() bool {
		counts, err := s.redis.PubSubNumSub(s.t.Context(), iface.ResourceEventsPublishedChannel).Result()
		return err == nil && counts[iface.ResourceEventsPublishedChannel] == 1
	}, waitTestTimeout, 5*time.Millisecond)
	select {
	case w := <-done:
		s.t.Fatalf("the request returned instead of waiting: %s", w.Body.String())
	case <-time.After(50 * time.Millisecond):
	}
}

// requireDone returns the response of a request that should finish promptly.
func (s *resourceEventsSetup) requireDone(done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	s.t.Helper()
	select {
	case w := <-done:
		return w
	case <-time.After(waitTestTimeout):
		s.t.Fatal("the request did not return")
		return nil
	}
}

// notify sends the message the relay sends after publishing.
func (s *resourceEventsSetup) notify() {
	s.t.Helper()
	require.NoError(s.t, s.redis.Publish(s.t.Context(), iface.ResourceEventsPublishedChannel, "").Err())
}

func TestResourceEventsWaitWakesOnNotification(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	// With an hour between polls, only a notification can end the wait.
	s.routes.pollInterval = time.Hour
	s.createActors(0, "root.a")

	// Two requests share one subscription.
	query := url.Values{"from": {"latest"}, "kind": {"Actor"}, "namespace": {"root.b"}, "wait": {"30s"}}
	first := s.start(t.Context(), query)
	s.requireWaiting(first)
	second := s.start(t.Context(), query)
	s.requireWaiting(second)

	// An event that doesn't match wakes them, and they go back to waiting.
	s.createActors(time.Minute, "root.a")
	s.notify()
	s.requireWaiting(first)
	s.requireWaiting(second)

	// A matching event is returned to both.
	id := s.createActors(2*time.Minute, "root.b")[0]
	s.notify()
	for _, done := range []<-chan *httptest.ResponseRecorder{first, second} {
		page := s.decode(s.requireDone(done))
		require.Equal(t, []string{id.String()}, eventResourceIds(page))
		require.True(t, page.Metadata.CaughtUp)
	}
}

func TestResourceEventsWaitPollsWithoutNotification(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	require.Equal(t, time.Second, s.routes.pollInterval)
	s.routes.pollInterval = 20 * time.Millisecond

	// The event is published, but its notification is lost. The namespace leaves
	// out the event for the calling actor, which its first request creates.
	done := s.start(t.Context(), url.Values{"from": {"latest"}, "kind": {"Actor"}, "namespace": {"root.a"}, "wait": {"30s"}})
	s.requireWaiting(done)
	id := s.createActors(0, "root.a")[0]
	page := s.decode(s.requireDone(done))
	require.Equal(t, []string{id.String()}, eventResourceIds(page))
}

func TestResourceEventsWaitExpires(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	s.routes.pollInterval = 10 * time.Millisecond
	s.createActors(0, "root.a")
	latest := s.list(url.Values{"from": {"latest"}}).Metadata.Continue

	// With nothing published, the reader keeps the position it had, and the
	// stream itself is never queried.
	s.reader.queries = nil
	started := time.Now()
	page := s.list(url.Values{"continue": {latest}, "wait": {"100ms"}})
	require.GreaterOrEqual(t, time.Since(started), 100*time.Millisecond)
	require.Empty(t, page.Items)
	require.True(t, page.Metadata.CaughtUp)
	require.Equal(t, latest, page.Metadata.Continue)
	require.Empty(t, s.reader.queries)

	// Events that don't match move the position past them, so the next request
	// doesn't scan them again.
	done := s.start(t.Context(), url.Values{"from": {"latest"}, "kind": {"Tool"}, "wait": {"1s"}})
	s.requireWaiting(done)
	s.createActors(time.Minute, "root.a")
	page = s.decode(s.requireDone(done))
	require.Empty(t, page.Items)
	require.True(t, page.Metadata.CaughtUp)
	position, err := decodeResourceEventPosition(page.Metadata.Continue)
	require.NoError(t, err)
	bounds, err := s.db.GetResourceEventBounds(t.Context())
	require.NoError(t, err)
	require.Equal(t, bounds.Head, position.After)
}

func TestResourceEventsWaitReturnsAtOnce(t *testing.T) {
	s := setupResourceEvents(t, 2)
	s.routes.pollInterval = time.Hour
	s.createActors(0, "root.a", "root.b", "root.c")

	// Events are already available.
	page := s.decode(s.requireDone(s.start(t.Context(), url.Values{"wait": {"30s"}})))
	require.NotEmpty(t, page.Items)

	// Nothing matched in this window, but the reader isn't at the head yet.
	page = s.decode(s.requireDone(s.start(t.Context(), url.Values{"kind": {"Tool"}, "wait": {"30s"}})))
	require.Empty(t, page.Items)
	require.False(t, page.Metadata.CaughtUp)
}

func TestResourceEventsWaitEndsEarly(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	s.routes.pollInterval = time.Hour
	s.createActors(0, "root.a")
	latest := s.list(url.Values{"from": {"latest"}}).Metadata.Continue
	query := url.Values{"continue": {latest}, "wait": {"30s"}}

	// A client that goes away stops its request.
	ctx, cancel := context.WithCancel(t.Context())
	done := s.start(ctx, query)
	s.requireWaiting(done)
	cancel()
	s.requireDone(done)

	// Shutting down answers a waiting request with the position it had.
	done = s.start(t.Context(), query)
	s.requireWaiting(done)
	s.routes.OnHttpServerShutdown()
	require.Equal(t, latest, s.decode(s.requireDone(done)).Metadata.Continue)

	// A request that arrives afterwards doesn't wait, and stopping again is safe.
	s.decode(s.requireDone(s.start(t.Context(), query)))
	s.routes.OnHttpServerShutdown()
}

// TestResourceEventsWaitEndsWhilePublishing covers a stream that never goes
// quiet: every read is followed by another publish that doesn't match, so the
// head has always moved by the time the reader would wait.
func TestResourceEventsWaitEndsWhilePublishing(t *testing.T) {
	const wait = 100 * time.Millisecond
	const maxBatches = 5
	for name, tt := range map[string]struct {
		wait string
		// end ends the wait, and is called during the first read.
		end func(s *resourceEventsSetup)
	}{
		"expiry":   {wait.String(), func(*resourceEventsSetup) { time.Sleep(2 * wait) }},
		"shutdown": {"30s", func(s *resourceEventsSetup) { s.routes.OnHttpServerShutdown() }},
	} {
		t.Run(name, func(t *testing.T) {
			s := setupResourceEvents(t, resourceEventWindow)
			s.createActors(0, "root.a")

			// The publisher stops after a few batches, so that a request that
			// ignores the end fails the test instead of hanging it.
			batches := 0
			s.reader.afterList = func() {
				if batches == maxBatches {
					return
				}
				batches++
				s.createActors(time.Duration(batches)*time.Minute, "root.a")
				if batches == 1 {
					tt.end(s)
				}
			}

			// The request returns after the read during which the wait ended.
			page := s.list(url.Values{"kind": {"Tool"}, "wait": {tt.wait}})
			require.Empty(t, page.Items)
			require.Equal(t, 1, batches)

			// The next request resumes with the batch published meanwhile.
			position, err := decodeResourceEventPosition(page.Metadata.Continue)
			require.NoError(t, err)
			bounds, err := s.db.GetResourceEventBounds(t.Context())
			require.NoError(t, err)
			require.Less(t, position.After, bounds.Head)
		})
	}
}

func TestResourceEventsWaitWithoutRedis(t *testing.T) {
	s := setupResourceEvents(t, resourceEventWindow)
	s.routes.notifier = newResourceEventNotifier(nil)
	t.Cleanup(s.routes.OnHttpServerShutdown)
	s.routes.pollInterval = 20 * time.Millisecond

	// The first request creates the calling actor, so the next one only reads.
	s.list(url.Values{})

	// Polling alone finds the event.
	done := s.start(t.Context(), url.Values{"kind": {"Actor"}, "namespace": {"root.a"}, "wait": {"30s"}})
	id := s.createActors(0, "root.a")[0]
	require.Equal(t, []string{id.String()}, eventResourceIds(s.decode(s.requireDone(done))))
}
