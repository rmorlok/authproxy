package worker

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/rmorlok/authproxy/internal/apredis"
)

const (
	// relayLockKey is the Redis lock whose holder runs the resource change
	// relay. Only one worker relays at a time.
	relayLockKey = "worker:resource_change_relay"

	// relayLockLease is how long the relay lock is held between renewals. A
	// crashed holder is replaced within about one lease.
	relayLockLease = 30 * time.Second
)

// relayRunner keeps the resource change relay running on exactly one worker.
// Every worker runs one; each repeatedly tries to take the relay lock, and the
// holder runs the relay under apredis.RunWithMutex, which renews the lock and
// cancels the relay if a renewal fails. Workers that don't hold the lock retry
// every half lease.
type relayRunner struct {
	// relay runs the relay until its context is done. It is
	// iface.C.RunResourceChangeRelay in production.
	relay func(ctx context.Context) error

	// newMutex builds the lock for each attempt to take it.
	newMutex func() apredis.Mutex

	// lease is how long the lock is held between renewals, and retry is how
	// long a worker without the lock waits before trying again.
	lease time.Duration
	retry time.Duration

	// onHealth reports whether this worker is running the relay, and the error
	// that last stopped it, if any.
	onHealth func(isRelay bool, err error)

	logger *slog.Logger
}

// newRelayRunner builds a runner for relay that takes the relay lock in r.
func newRelayRunner(
	r apredis.Client,
	relay func(ctx context.Context) error,
	onHealth func(isRelay bool, err error),
	logger *slog.Logger,
) *relayRunner {
	return &relayRunner{
		relay: relay,
		newMutex: func() apredis.Mutex {
			return apredis.NewMutex(r, relayLockKey,
				apredis.MutexOptionLockFor(relayLockLease),
				apredis.MutexOptionDetailedLockMetadata(),
			)
		},
		lease:    relayLockLease,
		retry:    relayLockLease / 2,
		onHealth: onHealth,
		logger:   logger,
	}
}

// Run tries to hold the relay lock and run the relay until ctx is done. When
// ctx ends, such as on SIGTERM, the relay stops and the lock is released so
// another worker takes over without waiting for the lease to lapse.
func (rr *relayRunner) Run(ctx context.Context) {
	for {
		err := apredis.RunWithMutex(ctx, rr.newMutex(), rr.lease, func(ctx context.Context) error {
			rr.logger.Info("obtained resource change relay lock; relay running")
			rr.onHealth(true, nil)
			return rr.relay(ctx)
		})

		switch {
		case apredis.MutexIsErrNotObtained(err):
			// Another worker is relaying.
			rr.onHealth(false, nil)
		case ctx.Err() != nil:
			rr.onHealth(false, nil)
			rr.logger.Info("resource change relay stopped and lock released")
			return
		case errors.Is(err, apredis.ErrMutexLeaseLost):
			rr.onHealth(false, nil)
			rr.logger.Warn("lost resource change relay lock; relay stopped", "error", err)
		case err != nil:
			rr.onHealth(false, err)
			rr.logger.Error("resource change relay stopped", "error", err)
		default:
			// The relay only returns early when its context ends, which the
			// lease-loss case covers; treat anything else as a stop and retry.
			rr.onHealth(false, nil)
			rr.logger.Warn("resource change relay returned; retrying")
		}

		timer := time.NewTimer(rr.retry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
