package core

import (
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/backend"
	"github.com/cschleiden/go-workflows/client"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httperr"
	"github.com/rmorlok/authproxy/internal/migration"
	"github.com/rmorlok/authproxy/internal/tasks"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
	"github.com/stretchr/testify/require"
)

// newDestroyConnectorTestService pairs the real database and workflow backend.
// Tests can queue work before starting a worker to control the order of pickup.
func newDestroyConnectorTestService(t *testing.T) (*service, *apworkflows.Runtime) {
	t.Helper()
	cfg, db, raw := database.MustApplyBlankTestDbConfigRaw(t, nil)
	root := cfg.GetRoot()
	logger := slog.New(slog.DiscardHandler)
	require.NoError(t, apworkflows.RunMigrations(t.Context(), root, logger, migration.DirectionUp, nil))
	runtime, err := apworkflows.NewRuntime(root, nil, logger, apworkflows.WithPostgresDB(raw))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	return &service{db: db, wc: runtime, logger: logger}, runtime
}

// TestDestroyConnectorStartOrObserve simulates a lost submission response
// before worker pickup and again after the first activity commits.
func TestDestroyConnectorStartOrObserve(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 123456789, time.UTC)
	ctx := apctx.WithFixedClock(t.Context(), now)
	svc, runtime := newDestroyConnectorTestService(t)
	db := svc.db
	wc := client.New(runtime.Backend())

	// Accept an archived connector without a primary. Admission has no writes
	// to the connector itself, even when the caller loses the response.
	id := apid.New(apid.PrefixConnector)
	upsertConnectorGeneration(t, db, id, 1, database.ConnectorGenerationStateDraft)
	require.NoError(t, db.SetConnectorGenerationState(ctx, id, 1, database.ConnectorGenerationStateArchived))
	first, err := svc.DestroyConnector(ctx, id, iface.ConnectorLifecycleOptions{})
	require.NoError(t, err)
	require.Equal(t, tasks.TrackedViaWorkflow, first.TrackedVia)
	require.Equal(t, "core.connector.destroy.v1", first.WorkflowName)
	require.Equal(t, "core.connector.destroy.v1:"+id.String(), first.WorkflowInstanceId)
	require.NotEmpty(t, first.WorkflowExecutionId)
	require.Equal(t, string(apworkflows.DefaultQueue), first.WorkflowQueue)
	generation, err := db.NewestConnectorGenerationForId(ctx, id)
	require.NoError(t, err)
	require.Equal(t, database.ConnectorStateArchived, generation.State)

	// Retry with a later proposed deadline both before and after preparation.
	retry := apctx.WithFixedClock(ctx, now.Add(time.Minute))
	opts := iface.ConnectorLifecycleOptions{Timeout: time.Hour}
	pending, err := svc.DestroyConnector(retry, id, opts)
	require.NoError(t, err)
	require.Equal(t, first, pending)
	require.NoError(t, db.PrepareConnectorDestroy(retry, id))
	prepared, err := svc.DestroyConnector(retry, id, opts)
	require.NoError(t, err)
	require.Equal(t, first, prepared)

	// Inspect the winning execution's persisted input, including queue time.
	active, err := wc.GetActiveWorkflowInstance(ctx, first.WorkflowInstanceId)
	require.NoError(t, err)
	require.Equal(t, first.WorkflowExecutionId, active.Instance.ExecutionID)
	require.Len(t, active.Inputs, 1)
	var input destroyConnectorWorkflowInputV1
	require.NoError(t, runtime.Backend().Options().Converter.From(active.Inputs[0], &input))
	require.Equal(t, id, input.ConnectorID)
	require.Equal(t, now.Add(10*time.Minute), input.Deadline)

	// A destroying row without a running execution cannot start fresh work.
	orphan := apid.New(apid.PrefixConnector)
	upsertConnectorGeneration(t, db, orphan, 1, database.ConnectorGenerationStateDraft)
	require.NoError(t, db.PrepareConnectorDestroy(ctx, orphan))
	task, err := svc.DestroyConnector(ctx, orphan, opts)
	var conflict *httperr.Error
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, http.StatusConflict, conflict.Status)
	require.Nil(t, task)
	_, err = wc.GetActiveWorkflowInstance(ctx, destroyConnectorWorkflowInstanceID(orphan))
	require.ErrorIs(t, err, backend.ErrInstanceNotFound)

	// Even a matching workflow name and stable ID cannot authorize joining a
	// different connector stored in the original input.
	_, err = wc.CreateWorkflowInstance(ctx, client.WorkflowInstanceOptions{
		InstanceID: destroyConnectorWorkflowInstanceID(orphan),
	}, WorkflowNameDestroyConnectorV1, input)
	require.NoError(t, err)
	task, err = svc.DestroyConnector(ctx, orphan, opts)
	require.ErrorIs(t, err, apworkflows.ErrWorkflowTargetMismatch)
	require.Nil(t, task)
}

// TestDestroyConnectorAdmissionErrors verifies that failures leave the
// connector available and never issue a token for unconfirmed work.
func TestDestroyConnectorAdmissionErrors(t *testing.T) {
	ctx := apctx.WithFixedClock(t.Context(), time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC))
	_, db := database.MustApplyBlankTestDbConfig(t, nil)
	id := apid.New(apid.PrefixConnector)
	starter := &fakeDisconnectWorkflowClient{err: errors.New("start failed")}
	svc := &service{db: db, wc: starter}

	// Invalid targets, invalid budgets and missing connectors never enqueue.
	for _, tc := range []struct {
		id      apid.ID
		timeout time.Duration
		status  int
	}{
		{apid.Nil, 0, http.StatusBadRequest},
		{apid.New(apid.PrefixConnectorGeneration), 0, http.StatusBadRequest},
		{id, -time.Second, http.StatusBadRequest},
		{id, time.Minute, http.StatusNotFound},
	} {
		task, err := svc.DestroyConnector(ctx, tc.id, iface.ConnectorLifecycleOptions{Timeout: tc.timeout})
		var httpErr *httperr.Error
		require.ErrorAs(t, err, &httpErr)
		require.Equal(t, tc.status, httpErr.Status)
		require.Nil(t, task)
	}
	require.Nil(t, starter.workflow)

	// The request's custom budget is fixed at submission. A failed submission
	// cannot advance the connector or its generation.
	upsertConnectorGeneration(t, db, id, 1, database.ConnectorGenerationStatePrimary)
	task, err := svc.DestroyConnector(ctx, id, iface.ConnectorLifecycleOptions{Timeout: time.Minute})
	require.ErrorIs(t, err, starter.err)
	require.Nil(t, task)
	require.Equal(t, []any{destroyConnectorWorkflowInputV1{
		ConnectorID: id,
		Deadline:    apctx.GetClock(ctx).Now().Add(time.Minute),
	}}, starter.args)
	generation, err := db.NewestConnectorGenerationForId(ctx, id)
	require.NoError(t, err)
	require.Equal(t, database.ConnectorStateActive, generation.State)
	require.Equal(t, database.ConnectorGenerationStatePrimary, generation.GenerationState)

	// Missing workflow infrastructure also fails before preparation.
	svc.wc = nil
	task, err = svc.DestroyConnector(ctx, id, iface.ConnectorLifecycleOptions{})
	require.ErrorContains(t, err, "workflow client is not configured")
	require.Nil(t, task)
}
