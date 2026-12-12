package worker

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/apredis"
	"github.com/stretchr/testify/require"
)

// fakeRelay counts how many relays are running, across runners.
type fakeRelay struct {
	running    atomic.Int32
	maxRunning atomic.Int32
	starts     atomic.Int32
}

// run blocks like a relay until ctx is done.
func (f *fakeRelay) run(ctx context.Context) error {
	f.starts.Add(1)
	n := f.running.Add(1)
	for {
		m := f.maxRunning.Load()
		if n <= m || f.maxRunning.CompareAndSwap(m, n) {
			break
		}
	}
	<-ctx.Done()
	f.running.Add(-1)
	return nil
}

// testRelayRunner builds a runner on r with a short lease and retry.
func testRelayRunner(r apredis.Client, relay *fakeRelay, health *workerHealth) *relayRunner {
	const lease = 300 * time.Millisecond
	return &relayRunner{
		relay: relay.run,
		newMutex: func() apredis.Mutex {
			return apredis.NewMutex(r, relayLockKey, apredis.MutexOptionLockFor(lease))
		},
		lease:    lease,
		retry:    50 * time.Millisecond,
		onHealth: health.onRelayHealthCheck,
		logger:   aplog.NewNoopLogger(),
	}
}

func TestRelayRunnerHoldsLockForOneWorker(t *testing.T) {
	_, r := apredis.MustApplyTestConfig(nil)
	relay := &fakeRelay{}
	firstHealth, secondHealth := &workerHealth{}, &workerHealth{}

	// Two workers compete for the relay lock; exactly one runs the relay.
	firstCtx, stopFirst := context.WithCancel(context.Background())
	firstDone := make(chan struct{})
	go func() { testRelayRunner(r, relay, firstHealth).Run(firstCtx); close(firstDone) }()
	require.Eventually(t, func() bool { return relay.running.Load() == 1 }, 2*time.Second, 10*time.Millisecond)

	secondCtx, stopSecond := context.WithCancel(context.Background())
	defer stopSecond()
	secondDone := make(chan struct{})
	go func() { testRelayRunner(r, relay, secondHealth).Run(secondCtx); close(secondDone) }()

	// Over several lease renewals the second worker never starts a relay.
	time.Sleep(time.Second)
	require.Equal(t, int32(1), relay.maxRunning.Load())
	require.True(t, firstHealth.isResourceChangeRelay.Load())
	require.False(t, secondHealth.isResourceChangeRelay.Load())

	// Stopping the holder releases the lock at once, so the other worker takes
	// over on its next retry, well before the 300ms lease would have lapsed.
	stopFirst()
	<-firstDone
	require.False(t, firstHealth.isResourceChangeRelay.Load())
	require.Eventually(t, func() bool { return secondHealth.isResourceChangeRelay.Load() }, 200*time.Millisecond, 5*time.Millisecond)
	require.Equal(t, int32(1), relay.maxRunning.Load())

	stopSecond()
	<-secondDone
}

func TestRelayRunnerStopsWhenLockIsLost(t *testing.T) {
	_, r, server := apredis.MustApplyTestConfigWithServer(nil)
	relay := &fakeRelay{}
	health := &workerHealth{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { testRelayRunner(r, relay, health).Run(ctx); close(done) }()
	require.Eventually(t, func() bool { return relay.running.Load() == 1 }, 2*time.Second, 10*time.Millisecond)

	// Another holder takes the key, so the next renewal fails and the relay is
	// cancelled.
	server.Del(relayLockKey)
	require.NoError(t, server.Set(relayLockKey, "someone-else"))
	require.Eventually(t, func() bool { return relay.running.Load() == 0 }, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return !health.isResourceChangeRelay.Load() }, time.Second, 10*time.Millisecond)

	// Once the other holder's lock is gone, this worker takes the relay back.
	server.Del(relayLockKey)
	require.Eventually(t, func() bool { return relay.running.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(2), relay.starts.Load())

	cancel()
	<-done
}
