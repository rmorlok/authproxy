package routes

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/backend"
	"github.com/cschleiden/go-workflows/client"
	"github.com/cschleiden/go-workflows/workflow"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core"
	"github.com/rmorlok/authproxy/internal/database"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	apiv1alpha1 "github.com/rmorlok/authproxy/internal/schema/api/v1alpha1"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/tasks"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
	"github.com/stretchr/testify/require"
)

// migrationRouteWorkflowClient records admission without starting worker runs.
type migrationRouteWorkflowClient struct {
	apworkflows.Client // The route only submits work.
	calls              int
	options            client.WorkflowInstanceOptions
	name               workflow.Workflow
	args               []any
	err                error
}

// StartOrObserveWorkflowInstance rejects attempts to join a migration, which
// must still return a conflict for a duplicate request.
func (c *migrationRouteWorkflowClient) StartOrObserveWorkflowInstance(
	context.Context, apworkflows.WorkflowStart,
) (*workflow.Instance, error) {
	panic("unexpected start-or-observe for ToolSet migration")
}

// CreateWorkflowInstance captures each enqueue and returns a trackable instance
// or the configured backend error.
func (c *migrationRouteWorkflowClient) CreateWorkflowInstance(
	_ context.Context,
	options client.WorkflowInstanceOptions,
	name workflow.Workflow,
	args ...any,
) (*workflow.Instance, error) {
	c.calls++
	c.options, c.name, c.args = options, name, args
	if c.err != nil {
		return nil, c.err
	}
	return &workflow.Instance{InstanceID: options.InstanceID, ExecutionID: "migration-test-execution"}, nil
}

// migrationRouteFixture has an installed connection, a pending connection, and
// three ToolSet generations in their ancestor namespace.
type migrationRouteFixture struct {
	*toolsTestSetup
	connections map[string]*database.Connection
	workflow    *migrationRouteWorkflowClient
	binding     *database.ToolSetBinding
	toolSet     *database.ToolSet
}

// newMigrationRouteFixture installs generation 1, publishes 2, and leaves 3
// in draft so the route tests exercise real core admission against the database.
func newMigrationRouteFixture(t *testing.T) *migrationRouteFixture {
	t.Helper()
	ctx := context.Background()
	wc := &migrationRouteWorkflowClient{}
	setup, connections := newToolsTestSetup(t, core.WithWorkflowClient(wc))
	connection := connections["calendar"]
	id := apid.ID(bindToolSet(t, setup, "root", "shared-tools", connection.Id))
	toolSet, err := setup.Db.GetToolSet(ctx, id)
	require.NoError(t, err)
	binding, err := setup.Db.GetToolSetBindingForConnection(ctx, id, connection.Id)
	require.NoError(t, err)
	binding, err = setup.Db.InstallExplicitToolSetInventory(ctx, database.ToolSetInventoryInstall{
		BindingId:                binding.Id,
		ExpectedEpoch:            binding.Epoch,
		ExpectedSelectorRevision: toolSet.SelectorRevision,
		Generation:               1,
	})
	require.NoError(t, err)

	// Publish a target while keeping generation 1 installed on just calendar.
	primary := toolsetschema.ToolSetReleaseStatePrimary
	patch := toolsetschema.NewToolSetPatch()
	patch.Spec.Release = &toolsetschema.ToolSetReleaseSpecPatch{DesiredState: &primary}
	_, err = setup.Core.CreateToolSetGeneration(ctx, id, patch)
	require.NoError(t, err)
	_, err = setup.Core.CreateToolSetGeneration(ctx, id, nil)
	require.NoError(t, err)
	_, err = setup.Db.CreateToolSetBinding(ctx, id, connections["crm"].Id, toolSet.SelectorRevision)
	require.NoError(t, err)

	return &migrationRouteFixture{setup, connections, wc, binding, toolSet}
}

// request builds the standard action targeting generation 2 by immutable IDs.
func (f *migrationRouteFixture) request(connection *database.Connection) apiv1alpha1.Action[schemaapi.ConnectionToolSetGenerationMigrationSpec, struct{}] {
	ref := toolsetschema.NewToolSetReference(f.toolSet.Id)
	ref.Generation = 2
	return apiv1alpha1.NewActionRequest(
		schemaapi.ConnectionToolSetGenerationMigrationActionKind,
		connectionschema.NewConnectionReference(connection.Id),
		schemaapi.ConnectionToolSetGenerationMigrationSpec{ToolSetRef: ref},
	)
}

// migrationRoutePath targets a connection by path ID, regardless of how the
// action payload describes the connection.
func migrationRoutePath(connectionID apid.ID) string {
	return "/connections/" + connectionID.String() + "/_migrateToolSetGeneration"
}

// permissions provides only the two scoped grants needed to start migration.
func (f *migrationRouteFixture) permissions() []aschema.Permission {
	connection := f.connections["calendar"]
	return []aschema.Permission{
		{Namespace: connection.Namespace, Resources: []string{"connections"}, Verbs: []string{"update"}, ResourceIds: []string{connection.Id.String()}},
		{Namespace: f.toolSet.Namespace, Resources: []string{"toolsets"}, Verbs: []string{"list/generations"}, ResourceIds: []string{f.toolSet.Id.String()}},
	}
}

// TestMigrateToolSetGenerationAcceptsScopedReferences checks both reference
// forms and verifies that the response tracks admission for the requesting actor.
func TestMigrateToolSetGenerationAcceptsScopedReferences(t *testing.T) {
	ctx := context.Background()
	f := newMigrationRouteFixture(t)
	connection := f.connections["calendar"]
	for _, reference := range []string{"ids", "names", "ids and names"} {
		t.Run(reference, func(t *testing.T) {
			req := f.request(connection)
			if reference != "ids" {
				req.Metadata.Target.Name, req.Metadata.Target.Namespace = connection.Name, connection.Namespace
				req.Spec.ToolSetRef.Name, req.Spec.ToolSetRef.Namespace = f.toolSet.Name, f.toolSet.Namespace
			}
			if reference == "names" {
				req.Metadata.Target.ID, req.Spec.ToolSetRef.ID = "", ""
				timeout := int64(schemaapi.ConnectionToolSetMigrationMaxTimeoutSeconds)
				req.Spec.TimeoutSeconds = &timeout
			}
			// The parent-owned ToolSet needs list/generations but neither resource
			// needs a get grant.
			previousCalls := f.workflow.calls
			w := f.do(t, http.MethodPost, migrationRoutePath(connection.Id), req, f.permissions())
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Equal(t, previousCalls+1, f.workflow.calls)
			var result schemaapi.ConnectionToolSetGenerationMigrationAction
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			require.NoError(t, result.ValidateResponse(schemaapi.ConnectionToolSetGenerationMigrationActionKind))
			require.Equal(t, req.Metadata.Target, result.Metadata.Target)
			require.Equal(t, req.Spec, result.Spec)

			// The queued payload is fenced to the installed binding and exact target.
			require.Equal(t, core.WorkflowNameMigrateToolSetBindingV1, f.workflow.name)
			require.Equal(t, core.WorkflowNameMigrateToolSetBindingV1+":"+f.binding.Id.String(), f.workflow.options.InstanceID)
			require.Equal(t, apworkflows.DefaultQueue, f.workflow.options.Queue)
			require.Len(t, f.workflow.args, 1)
			payload, err := json.Marshal(f.workflow.args[0])
			require.NoError(t, err)
			var target struct {
				BindingID         apid.ID
				ExpectedEpoch     uint64
				AppliedGeneration uint64
				SelectorRevision  uint64
				TargetGeneration  uint64
			}
			require.NoError(t, json.Unmarshal(payload, &target))
			require.Equal(t, f.binding.Id, target.BindingID)
			require.Equal(t, f.binding.Epoch, target.ExpectedEpoch)
			require.EqualValues(t, 1, target.AppliedGeneration)
			require.Equal(t, f.toolSet.SelectorRevision, target.SelectorRevision)
			require.EqualValues(t, 2, target.TargetGeneration)

			// The token identifies the new workflow and is bound to the JWT actor.
			info, err := tasks.FromSecureEncryptedString(ctx, f.Encrypt, result.Status.TaskID)
			require.NoError(t, err)
			actor, err := f.Db.GetActorByExternalId(ctx, "root", "tool-admin")
			require.NoError(t, err)
			require.Equal(t, &tasks.TaskInfo{
				TrackedVia:          tasks.TrackedViaWorkflow,
				ActorId:             actor.Id,
				WorkflowInstanceId:  f.workflow.options.InstanceID,
				WorkflowExecutionId: "migration-test-execution",
				WorkflowName:        core.WorkflowNameMigrateToolSetBindingV1,
				WorkflowQueue:       string(apworkflows.DefaultQueue),
			}, info)

			// Admission never replaces an inventory synchronously.
			stored, err := f.Db.GetToolSetBinding(ctx, f.binding.Id)
			require.NoError(t, err)
			require.Equal(t, f.binding.AppliedGeneration, stored.AppliedGeneration)
			require.Equal(t, f.binding.InventoryRevision, stored.InventoryRevision)
		})
	}
}

// TestMigrateToolSetGenerationRequiresBothGrants checks that permission verbs,
// IDs, and resource namespaces all apply before workflow admission.
func TestMigrateToolSetGenerationRequiresBothGrants(t *testing.T) {
	f := newMigrationRouteFixture(t)
	connection := f.connections["calendar"]
	req := f.request(connection)
	for _, test := range []struct {
		name   string
		change func([]aschema.Permission)
	}{
		{"connection get only", func(p []aschema.Permission) { p[0].Verbs = []string{"get"} }},
		{"connection update for another ID", func(p []aschema.Permission) { p[0].ResourceIds = []string{f.connections["crm"].Id.String()} }},
		{"ToolSet get only", func(p []aschema.Permission) { p[1].Verbs = []string{"get"} }},
		{"generation read for another ID", func(p []aschema.Permission) { p[1].ResourceIds = []string{apid.New(apid.PrefixToolSet).String()} }},
		{"generation read in the connection namespace", func(p []aschema.Permission) { p[1].Namespace = connection.Namespace }},
	} {
		t.Run(test.name, func(t *testing.T) {
			grants := f.permissions()
			test.change(grants)
			w := f.do(t, http.MethodPost, migrationRoutePath(connection.Id), req, grants)
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			require.Zero(t, f.workflow.calls)
		})
	}
}

// TestMigrateToolSetGenerationRejectsInvalidOrUnavailableTargets checks
// request validation, binding eligibility, and duplicate workflow admission.
func TestMigrateToolSetGenerationRejectsInvalidOrUnavailableTargets(t *testing.T) {
	f := newMigrationRouteFixture(t)
	calendar := f.connections["calendar"]
	request := f.request(calendar)
	conflictingConnection := request
	conflictingConnection.Metadata.Target.Name = f.connections["crm"].Name
	conflictingConnection.Metadata.Target.Namespace = calendar.Namespace
	conflictingToolSet := request
	conflictingToolSet.Spec.ToolSetRef.Name, conflictingToolSet.Spec.ToolSetRef.Namespace = "wrong-name", f.toolSet.Namespace
	missingToolSet := request
	missingToolSet.Spec.ToolSetRef.ID = apid.New(apid.PrefixToolSet).String()
	noGeneration := request
	noGeneration.Spec.ToolSetRef.Generation = 0
	missingGeneration := request
	missingGeneration.Spec.ToolSetRef.Generation = 4
	draft := request
	draft.Spec.ToolSetRef.Generation = 3
	overCap, overflow := request, request
	overCapSeconds := int64(1801)
	overflowSeconds := int64(math.MaxInt64/int64(time.Second) + 1)
	overCap.Spec.TimeoutSeconds, overflow.Spec.TimeoutSeconds = &overCapSeconds, &overflowSeconds

	// Absent or invalid resources and contradictory references cannot queue work.
	for _, test := range []struct {
		name         string
		connectionID apid.ID
		body         any
		status       int
	}{
		{"invalid body", calendar.Id, map[string]any{"kind": "ToolSet"}, http.StatusBadRequest},
		{"conflicting connection identity", calendar.Id, conflictingConnection, http.StatusBadRequest},
		{"conflicting ToolSet identity", calendar.Id, conflictingToolSet, http.StatusBadRequest},
		{"omitted target generation", calendar.Id, noGeneration, http.StatusBadRequest},
		{"timeout over service limit", calendar.Id, overCap, http.StatusBadRequest},
		{"timeout over duration range", calendar.Id, overflow, http.StatusBadRequest},
		{"missing connection", apid.New(apid.PrefixConnection), request, http.StatusNotFound},
		{"missing logical ToolSet", calendar.Id, missingToolSet, http.StatusNotFound},
		{"missing target generation", calendar.Id, missingGeneration, http.StatusNotFound},
		{"missing binding", f.connections["other"].Id, f.request(f.connections["other"]), http.StatusNotFound},
		{"draft target", calendar.Id, draft, http.StatusConflict},
		{"pending binding", f.connections["crm"].Id, f.request(f.connections["crm"]), http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := f.do(t, http.MethodPost, migrationRoutePath(test.connectionID), test.body, aschema.AllPermissions())
			require.Equal(t, test.status, w.Code, w.Body.String())
			require.Zero(t, f.workflow.calls)
		})
	}

	// The workflow backend reports an existing migration for this binding.
	f.workflow.err = backend.ErrInstanceAlreadyExists
	w := f.do(t, http.MethodPost, migrationRoutePath(calendar.Id), request, f.permissions())
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Equal(t, 1, f.workflow.calls)
	require.NotContains(t, w.Body.String(), "taskId")
}
