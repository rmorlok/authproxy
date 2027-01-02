package workflows

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/backend"
	"github.com/cschleiden/go-workflows/client"
	"github.com/cschleiden/go-workflows/registry"
	wfworker "github.com/cschleiden/go-workflows/worker"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/migration"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/stretchr/testify/require"
)

// newStartTestDatabase returns a factory for independent runtime handles on
// the same migrated database, as used by separate API and worker processes.
func newStartTestDatabase(t *testing.T) func() *Runtime {
	t.Helper()
	cfg, _, _ := database.MustApplyBlankTestDbConfigRaw(t, nil)
	root := cfg.GetRoot()
	logger := slog.New(slog.DiscardHandler)
	require.NoError(t, RunMigrations(t.Context(), root, logger, migration.DirectionUp, nil))

	return func() *Runtime {
		t.Helper()
		var opts []RuntimeOption
		if pg, ok := root.Database.InnerVal.(*config.DatabasePostgres); ok {
			db, err := sql.Open("pgx", pg.GetDsn())
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			opts = append(opts, WithPostgresDB(db))
		}
		r, err := NewRuntime(root, nil, logger, opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
}

// TestStartOrObserveConcurrent exercises the database fence across independent
// clients, before a worker has had a chance to record any history.
func TestStartOrObserveConcurrent(t *testing.T) {
	open := newStartTestDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	clients := []*Runtime{open(), open()}
	start := NewWorkflowStart("test.destroy.v1:one", "test.destroy.v1", "one", func(a, b string) bool { return a == b })

	// Start both requests together without sharing a connection or Go lock.
	ready := make(chan struct{})
	var wg sync.WaitGroup
	var instances [2]*wflib.Instance
	var errs [2]error
	for i, r := range clients {
		wg.Go(func() {
			<-ready
			instances[i], errs[i] = r.StartOrObserveWorkflowInstance(ctx, start)
		})
	}
	close(ready)
	wg.Wait()

	// Both requests must identify the same execution and only one may exist.
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, instances[0], instances[1])
	diag, err := clients[0].DiagnosticBackend()
	require.NoError(t, err)
	rows, err := diag.GetWorkflowInstances(ctx, "", "", 2)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, instances[0], rows[0].Instance)
}

// TestStartOrObserveQueueMismatch ensures a stable ID alone never lets an
// authorized caller join work on a different queue.
func TestStartOrObserveQueueMismatch(t *testing.T) {
	r := newStartTestDatabase(t)()
	ctx := t.Context()
	start := NewWorkflowStart("test.destroy.v1:queued", "test.destroy.v1", "one", func(a, b string) bool { return a == b })

	// Match the workflow and original target, changing only the queue.
	_, err := r.CreateWorkflowInstance(ctx, client.WorkflowInstanceOptions{
		InstanceID: start.InstanceID, Queue: "other",
	}, start.Name, start.Input())
	require.NoError(t, err)

	// The backend reports a duplicate, but joining it would be incorrect.
	_, err = r.StartOrObserveWorkflowInstance(ctx, start)
	require.ErrorIs(t, err, ErrWorkflowTargetMismatch)
}

// TestStartOrObserveRecovery exercises a lost response, retries before and
// after dispatch, and reuse of the same stable ID after completion.
func TestStartOrObserveRecovery(t *testing.T) {
	open := newStartTestDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// The path and original creation time identify a namespace. A caller's
	// proposed deadline is deliberately excluded from that identity.
	type input struct {
		Path      string
		CreatedAt time.Time
		Deadline  time.Time
	}
	const name = "test.destroy.v1"
	const id = name + ":stable"
	sameTarget := func(a, b input) bool { return a.Path == b.Path && a.CreatedAt.Equal(b.CreatedAt) }
	created := time.Date(2026, 12, 1, 12, 0, 0, 123456789, time.UTC)
	first := input{"root.team", created, created.Add(time.Hour)}
	request := NewWorkflowStart(id, name, first, sameTarget)
	observe := request
	observe.ObserveOnly = true

	// Observation alone cannot launch a missing workflow.
	issuer := open()
	_, err := issuer.StartOrObserveWorkflowInstance(ctx, observe)
	require.ErrorIs(t, err, backend.ErrInstanceNotFound)
	winner, err := issuer.StartOrObserveWorkflowInstance(ctx, request)
	require.NoError(t, err)
	require.NoError(t, issuer.Close())

	// A new runtime recovers the pending start using only the stable ID and
	// original target, even if the first caller never received its response.
	r := open()
	retry := first
	retry.Deadline = first.Deadline.Add(time.Hour)
	recovered, err := r.StartOrObserveWorkflowInstance(ctx, NewWorkflowStart(id, name, retry, sameTarget))
	require.NoError(t, err)
	require.Equal(t, winner, recovered)

	// An unrelated workflow or a replacement namespace cannot join this run.
	_, err = r.StartOrObserveWorkflowInstance(ctx, NewWorkflowStart(id, "other.v1", first, sameTarget))
	require.ErrorIs(t, err, ErrWorkflowTargetMismatch)
	replacement := first
	replacement.CreatedAt = first.CreatedAt.Add(time.Microsecond)
	next := NewWorkflowStart(id, name, replacement, sameTarget)
	_, err = r.StartOrObserveWorkflowInstance(ctx, next)
	require.ErrorIs(t, err, ErrWorkflowTargetMismatch)

	// Keep the execution active after its start event has moved into history.
	worker, err := NewWorker(r, &wfworker.DefaultOptions)
	require.NoError(t, err)
	require.NoError(t, worker.RegisterWorkflow(func(ctx wflib.Context, in input) (input, error) {
		wflib.NewSignalChannel[bool](ctx, "finish").Receive(ctx)
		return in, nil
	}, registry.WithName(name)))
	workerCtx, stop := context.WithCancel(ctx)
	defer func() {
		stop()
		require.NoError(t, worker.WaitForCompletion())
	}()
	require.NoError(t, worker.Start(workerCtx))
	require.Eventually(t, func() bool {
		events, err := r.GetWorkflowInstanceHistory(ctx, winner, nil)
		return err == nil && len(events) > 0
	}, 10*time.Second, 20*time.Millisecond)
	observed, err := r.StartOrObserveWorkflowInstance(ctx, observe)
	require.NoError(t, err)
	require.Equal(t, winner, observed)

	// Read what the worker actually received, including the original deadline.
	require.NoError(t, r.client.SignalWorkflow(ctx, id, "finish", true))
	result, err := client.GetWorkflowResult[input](ctx, r.client, winner, 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, first, result)

	// The completed run remains pollable but no longer owns the stable ID.
	_, err = r.StartOrObserveWorkflowInstance(ctx, observe)
	require.ErrorIs(t, err, backend.ErrInstanceNotFound)
	fresh, err := r.StartOrObserveWorkflowInstance(ctx, next)
	require.NoError(t, err)
	require.Equal(t, id, fresh.InstanceID)
	require.NotEqual(t, winner.ExecutionID, fresh.ExecutionID)
}
