package core

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apasynq/mock"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/apredis"
	"github.com/rmorlok/authproxy/internal/config"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/encrypt"
	"github.com/rmorlok/authproxy/internal/httpf"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/stretchr/testify/require"
)

// toolSetReconcileTest runs reconciliation against a real database and core
// service. The asynq client is a mock because tests invoke the pass directly.
type toolSetReconcileTest struct {
	ctx      context.Context
	db       database.DB
	encrypt  encrypt.E
	service  *service
	enqueued *[]*asynq.Task

	// onEnqueue, when set, runs as each task is enqueued. It stands in for a
	// worker that picks a task up immediately, before the caller continues.
	onEnqueue func(ctx context.Context, task *asynq.Task)

	// enqueueErr, when set, is returned for every enqueue and nothing is
	// queued, as when Redis is unavailable.
	enqueueErr error
}

// newToolSetReconcileTest creates the namespaces the scenarios select across.
// root.team_a and root.teamXa differ only where LIKE's `_` wildcard would match.
func newToolSetReconcileTest(t *testing.T) *toolSetReconcileTest {
	t.Helper()
	cfg := config.FromRoot(&sconfig.Root{})
	cfg, db := database.MustApplyBlankTestDbConfig(t, cfg)
	cfg, rds := apredis.MustApplyTestConfig(cfg)
	h := httpf.CreateFactory(cfg, rds, nil, aplog.NewNoopLogger())
	cfg, e := encrypt.NewTestEncryptService(cfg, db)

	// Record every enqueued task so trigger tests can assert on them.
	r := &toolSetReconcileTest{ctx: context.Background(), db: db, encrypt: e, enqueued: &[]*asynq.Task{}}
	ac := mock.NewMockClient(gomock.NewController(t))
	ac.EXPECT().EnqueueContext(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
			if r.enqueueErr != nil {
				return nil, r.enqueueErr
			}
			*r.enqueued = append(*r.enqueued, task)
			if r.onEnqueue != nil {
				r.onEnqueue(ctx, task)
			}
			return nil, nil
		}).AnyTimes()

	r.service = NewCoreService(cfg, db, e, rds, h, ac, aplog.NewNoopLogger()).(*service)

	for _, path := range []string{"root.team_a", "root.team_a.sub", "root.teamXa"} {
		require.NoError(t, db.CreateNamespace(r.ctx, &database.Namespace{Path: path}))
	}

	return r
}

// connection stores a connection with the supplied placement, state, and labels.
func (r *toolSetReconcileTest) connection(
	t *testing.T,
	namespace string,
	name string,
	state database.ConnectionState,
	labels map[string]string,
) *database.Connection {
	t.Helper()
	connection := &database.Connection{
		Id:                  apid.New(apid.PrefixConnection),
		Namespace:           namespace,
		Name:                scommon.ResourceName(name),
		State:               state,
		ConnectorId:         apid.New(apid.PrefixConnector),
		ConnectorGeneration: 1,
		Labels:              labels,
	}
	require.NoError(t, r.db.CreateConnection(r.ctx, connection))

	// Reload so the test sees the labels the reconciler reads.
	stored, err := r.db.GetConnection(r.ctx, connection.Id)
	require.NoError(t, err)
	return stored
}

// toolTemplate builds a compilable explicit template with the supplied key.
func toolTemplate(key string) toolsetschema.ToolTemplate {
	return toolsetschema.ToolTemplate{
		Key: key,
		Metadata: &toolsetschema.ToolTemplateMetadata{
			Name:        scommon.ResourceName(key),
			Labels:      map[string]string{"capability": key},
			Annotations: map[string]string{"owner": "reconcile-test"},
		},
		Spec: toolschema.ToolDefinition{
			Description: "Generated " + key,
			Verbs:       []string{"tool:" + key},
			InputSchema: []byte(`{"type":"object"}`),
			ProxyHTTP:   &toolschema.ProxyHTTP{Method: "GET", URL: "https://example.com/" + key},
		},
	}
}

// toolSet creates a ToolSet in root.team_a selecting provider=calendar across
// that namespace's subtree, with the requested first release state.
func (r *toolSetReconcileTest) toolSet(
	t *testing.T,
	name string,
	state toolsetschema.ToolSetReleaseState,
	templates ...toolsetschema.ToolTemplate,
) apid.ID {
	t.Helper()
	return r.toolSetIn(t, "root.team_a", name, state, templates...)
}

// toolSetIn creates a ToolSet like toolSet, owned by the supplied namespace and
// selecting provider=calendar across that namespace's subtree.
func (r *toolSetReconcileTest) toolSetIn(
	t *testing.T,
	namespace string,
	name string,
	state toolsetschema.ToolSetReleaseState,
	templates ...toolsetschema.ToolTemplate,
) apid.ID {
	t.Helper()
	created, err := r.service.CreateToolSet(r.ctx, &toolsetschema.ToolSet{
		TypeMeta: meta.NewTypeMeta(toolsetschema.ToolSetKind),
		Metadata: meta.ObjectMeta{
			Namespace: namespace,
			Name:      scommon.ResourceName(name),
		},
		Spec: toolsetschema.ToolSetSpec{
			ConnectionSelector: &toolsetschema.ConnectionSelector{
				MatchLabels: map[string]string{"provider": "calendar"},
			},
			Release: toolsetschema.ToolSetReleaseSpec{DesiredState: state},
			Definition: toolsetschema.ToolSetDefinition{
				Source: toolsetschema.ToolSetSource{
					Explicit: &toolsetschema.ExplicitSource{Tools: templates},
				},
			},
		},
	})
	require.NoError(t, err)
	return created.GetId()
}

// releasePatch requests the supplied state, optionally replacing the definition.
func releasePatch(
	state toolsetschema.ToolSetReleaseState,
	definition *toolsetschema.ToolSetDefinition,
) *toolsetschema.ToolSetPatch {
	patch := toolsetschema.NewToolSetPatch()
	patch.Spec.Release = &toolsetschema.ToolSetReleaseSpecPatch{DesiredState: &state}
	patch.Spec.Definition = definition
	return patch
}

// selectorPatch replaces the logical ToolSet's connection selector.
func selectorPatch(selector toolsetschema.ConnectionSelector) *toolsetschema.ToolSetPatch {
	patch := toolsetschema.NewToolSetPatch()
	patch.Spec.ConnectionSelector = &selector
	return patch
}

// generatedTools lists the live Tools one binding owns, sorted by source key.
func (r *toolSetReconcileTest) generatedTools(t *testing.T, binding *database.ToolSetBinding) []database.Tool {
	t.Helper()
	page := r.db.ListToolsBuilder().
		ForNamespaceMatcher("root.**").
		Limit(100).
		FetchPage(r.ctx)
	require.NoError(t, page.Error)

	owned := []database.Tool{}
	for _, tool := range page.Results {
		if tool.BindingId == binding.Id {
			owned = append(owned, tool)
		}
	}
	sort.Slice(owned, func(i, j int) bool { return owned[i].SourceKey < owned[j].SourceKey })
	return owned
}

// TestReconcileToolSetInstallsMatchingConnections covers first installation and
// which connections the selector picks.
func TestReconcileToolSetInstallsMatchingConnections(t *testing.T) {
	r := newToolSetReconcileTest(t)
	calendar := map[string]string{"provider": "calendar"}

	// One connection each for owner namespace, descendant, setup, other label,
	// and a namespace that only LIKE's `_` wildcard would select.
	owner := r.connection(t, "root.team_a", "owner", database.ConnectionStateConfigured, calendar)
	descendant := r.connection(t, "root.team_a.sub", "descendant", database.ConnectionStateConfigured, calendar)
	setup := r.connection(t, "root.team_a", "setup", database.ConnectionStateSetup, calendar)
	otherLabel := r.connection(t, "root.team_a", "other-label", database.ConnectionStateConfigured, map[string]string{"provider": "crm"})
	wildcard := r.connection(t, "root.teamXa", "wildcard", database.ConnectionStateConfigured, calendar)
	gone := r.connection(t, "root.team_a", "gone", database.ConnectionStateDisconnected, calendar)

	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"), toolTemplate("create"))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))

	// Both configured matches install the primary generation's complete inventory.
	for _, connection := range []*database.Connection{owner, descendant} {
		binding, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.NoError(t, err)
		require.Equal(t, uint64(1), *binding.AppliedGeneration)

		tools := r.generatedTools(t, binding)
		require.Len(t, tools, 2)
		require.Equal(t, "create", tools[0].SourceKey)
		require.Equal(t, "list", tools[1].SourceKey)

		// A generated Tool lives beside its connection and projects its template.
		require.Equal(t, connection.Namespace, tools[1].Namespace)
		require.Equal(t, connection.Id, tools[1].ConnectionId)
		require.Equal(t, "Generated list", tools[1].Description)
		require.Equal(t, []string{"tool:list"}, tools[1].Verbs)
		require.Equal(t, "list", tools[1].Labels["capability"])
		require.Equal(t, "reconcile-test", tools[1].Annotations["owner"])
		require.Equal(t, connection.Id.String(), tools[1].Labels["apxy/cxn/-/id"])
		require.True(t, strings.HasPrefix(string(tools[1].Name), "calendar-tools-list-"))

		// The stored definition is the template's, readable as a normal Tool.
		hydrated, err := r.service.GetTool(r.ctx, tools[1].Id)
		require.NoError(t, err)
		require.Equal(t, "https://example.com/list", hydrated.GetResource().Spec.ProxyHTTP.URL)
		require.Equal(t, id, hydrated.GetManagedByToolSetId())
	}

	// An unconfigured connection is recorded as waiting, with nothing installed.
	pending, err := r.db.GetToolSetBindingForConnection(r.ctx, id, setup.Id)
	require.NoError(t, err)
	require.Nil(t, pending.AppliedGeneration)
	require.Empty(t, r.generatedTools(t, pending))

	// Nonmatching connections gain no binding, nor does a disconnected one.
	for _, connection := range []*database.Connection{otherLabel, wildcard, gone} {
		_, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.ErrorIs(t, err, database.ErrNotFound)
	}
}

// TestReconcileToolSetIsIdempotent shows a repeated pass changes nothing, so a
// task retry after a partial failure is safe.
func TestReconcileToolSetIsIdempotent(t *testing.T) {
	r := newToolSetReconcileTest(t)
	connection := r.connection(t, "root.team_a", "owner", database.ConnectionStateConfigured, map[string]string{"provider": "calendar"})
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))

	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	first, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
	require.NoError(t, err)
	before := r.generatedTools(t, first)

	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	second, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
	require.NoError(t, err)

	// The same binding keeps its counters and its Tool identities.
	require.Equal(t, first.Id, second.Id)
	require.Equal(t, first.Epoch, second.Epoch)
	require.Equal(t, first.InventoryRevision, second.InventoryRevision)
	require.Equal(t, before[0].Id, r.generatedTools(t, second)[0].Id)
}

// TestReconcileToolSetPublication covers the lifecycle around primary changes.
func TestReconcileToolSetPublication(t *testing.T) {
	calendar := map[string]string{"provider": "calendar"}

	t.Run("a draft-only toolset waits, then installs once published", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		connection := r.connection(t, "root.team_a", "owner", database.ConnectionStateConfigured, calendar)
		id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStateDraft, toolTemplate("list"))

		// With no primary the binding records membership and stays pending.
		require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
		pending, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.NoError(t, err)
		require.Nil(t, pending.AppliedGeneration)

		// Publishing lets the same pending binding install.
		_, err = r.service.UpdateToolSetGeneration(r.ctx, id, 1, releasePatch(toolsetschema.ToolSetReleaseStatePrimary, nil))
		require.NoError(t, err)
		require.NoError(t, r.service.reconcileToolSet(r.ctx, id))

		installed, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.NoError(t, err)
		require.Equal(t, pending.Id, installed.Id)
		require.Equal(t, uint64(1), *installed.AppliedGeneration)
	})

	t.Run("a new primary leaves pins and reaches only new connections", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		existing := r.connection(t, "root.team_a", "existing", database.ConnectionStateConfigured, calendar)
		id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
		require.NoError(t, r.service.reconcileToolSet(r.ctx, id))

		// Publish generation 2 with a different inventory.
		definition := toolsetschema.ToolSetDefinition{Source: toolsetschema.ToolSetSource{
			Explicit: &toolsetschema.ExplicitSource{Tools: []toolsetschema.ToolTemplate{toolTemplate("search")}},
		}}
		_, err := r.service.CreateToolSetGeneration(r.ctx, id, releasePatch(toolsetschema.ToolSetReleaseStatePrimary, &definition))
		require.NoError(t, err)

		added := r.connection(t, "root.team_a", "added", database.ConnectionStateConfigured, calendar)
		require.NoError(t, r.service.reconcileToolSet(r.ctx, id))

		// The existing binding keeps generation 1 and its inventory.
		pinned, err := r.db.GetToolSetBindingForConnection(r.ctx, id, existing.Id)
		require.NoError(t, err)
		require.Equal(t, uint64(1), *pinned.AppliedGeneration)
		require.Equal(t, "list", r.generatedTools(t, pinned)[0].SourceKey)

		// The new connection installs the current primary.
		fresh, err := r.db.GetToolSetBindingForConnection(r.ctx, id, added.Id)
		require.NoError(t, err)
		require.Equal(t, uint64(2), *fresh.AppliedGeneration)
		require.Equal(t, "search", r.generatedTools(t, fresh)[0].SourceKey)
	})
}

// TestReconcileToolSetRemoval shows narrowing a selector removes only what the
// ToolSet owned on connections that stopped matching.
func TestReconcileToolSetRemoval(t *testing.T) {
	r := newToolSetReconcileTest(t)
	calendar := map[string]string{"provider": "calendar"}
	kept := r.connection(t, "root.team_a.sub", "kept", database.ConnectionStateConfigured, calendar)
	removed := r.connection(t, "root.team_a", "removed", database.ConnectionStateConfigured, calendar)

	// A second ToolSet and a standalone Tool share the connection losing its match.
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	other := r.toolSet(t, "other-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, other))

	standalone, err := r.service.CreateTool(r.ctx, &toolschema.Tool{
		TypeMeta: meta.NewTypeMeta(toolschema.ToolKind),
		Metadata: meta.ObjectMeta{Namespace: "root.team_a", Name: "standalone"},
		Spec: toolschema.ToolSpec{
			ConnectionRef: meta.ObjectReference{
				APIVersion: meta.APIVersionV1Alpha1,
				Kind:       "Connection",
				ID:         removed.Id.String(),
			},
			ToolDefinition: toolTemplate("standalone").Spec,
		},
	})
	require.NoError(t, err)

	staleBinding, err := r.db.GetToolSetBindingForConnection(r.ctx, id, removed.Id)
	require.NoError(t, err)
	require.Len(t, r.generatedTools(t, staleBinding), 1)

	// Narrow the selector to the descendant namespace and reconcile.
	_, err = r.service.UpdateToolSet(r.ctx, id, selectorPatch(toolsetschema.ConnectionSelector{
		Namespace:   "root.team_a.sub.**",
		MatchLabels: calendar,
	}))
	require.NoError(t, err)
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))

	// The nonmatching binding and its generated Tools are gone.
	_, err = r.db.GetToolSetBindingForConnection(r.ctx, id, removed.Id)
	require.ErrorIs(t, err, database.ErrNotFound)
	require.Empty(t, r.generatedTools(t, staleBinding))

	// The matching binding, the other ToolSet, and the standalone Tool are untouched.
	_, err = r.db.GetToolSetBindingForConnection(r.ctx, id, kept.Id)
	require.NoError(t, err)
	_, err = r.db.GetToolSetBindingForConnection(r.ctx, other, removed.Id)
	require.NoError(t, err)
	_, err = r.service.GetTool(r.ctx, standalone.GetId())
	require.NoError(t, err)
}

// TestReconcileToolSetMultipleToolSets attaches two ToolSets to one connection
// and checks that each owns an independent binding and inventory.
func TestReconcileToolSetMultipleToolSets(t *testing.T) {
	r := newToolSetReconcileTest(t)
	connection := r.connection(t, "root.team_a", "owner", database.ConnectionStateConfigured, map[string]string{"provider": "calendar"})

	// Matching template keys in two ToolSets are separate identities.
	first := r.toolSet(t, "first-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	second := r.toolSet(t, "second-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, first))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, second))

	firstBinding, err := r.db.GetToolSetBindingForConnection(r.ctx, first, connection.Id)
	require.NoError(t, err)
	secondBinding, err := r.db.GetToolSetBindingForConnection(r.ctx, second, connection.Id)
	require.NoError(t, err)

	require.NotEqual(t, firstBinding.Id, secondBinding.Id)
	require.NotEqual(t, r.generatedTools(t, firstBinding)[0].Id, r.generatedTools(t, secondBinding)[0].Id)
}

// deliverToolSetChanges stands in for the resource change relay: it claims every
// pending outbox change, marks it published, and hands each one the ToolSet
// change subscriber is interested in to that subscriber, as its task would. It
// returns the ToolSet changes it saw, interesting or not, in outbox order.
func (r *toolSetReconcileTest) deliverToolSetChanges(t *testing.T) []ResourceChange {
	t.Helper()
	claim, err := r.db.ClaimResourceChanges(r.ctx, 1000, time.Minute)
	require.NoError(t, err)
	_, err = r.db.MarkResourceChangesPublished(r.ctx, claim)
	require.NoError(t, err)

	sub := &toolSetChangeSubscriber{s: r.service}
	var toolSetChanges []ResourceChange
	for _, change := range claim.Changes {
		if change.Kind == ResourceKindToolSet {
			toolSetChanges = append(toolSetChanges, change.ResourceChangeRecord)
		}
		if sub.Interested(change.ResourceChangeRecord) {
			require.NoError(t, sub.Handle(r.ctx, change.ResourceChangeRecord))
		}
	}
	return toolSetChanges
}

// TestToolSetChangesReachSubscriber checks that ToolSet management writes reach
// the membership pass through the outbox rather than queueing it directly, and
// which of their changes the subscriber acts on.
func TestToolSetChangesReachSubscriber(t *testing.T) {
	r := newToolSetReconcileTest(t)
	sub := &toolSetChangeSubscriber{s: r.service}
	interesting := func(changes []ResourceChange) []bool {
		var result []bool
		for _, change := range changes {
			result = append(result, sub.Interested(change))
		}
		return result
	}

	// Creating a draft-only ToolSet queues nothing directly; its creation and
	// first draft reach the subscriber through the outbox.
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStateDraft, toolTemplate("list"))
	require.Empty(t, r.enqueuedOfType(taskTypeReconcileToolSet))
	created := r.deliverToolSetChanges(t)
	require.Equal(t, []bool{true, true}, interesting(created))
	require.Equal(t, id, created[0].ResourceId)

	// The pass that creation triggered already records the matching connection
	// as waiting for a first primary.
	connection := r.connection(t, "root.team_a", "calendar", database.ConnectionStateConfigured, map[string]string{"provider": "calendar"})
	r.deliverToolSetChanges(t)
	binding, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
	require.NoError(t, err)
	require.Nil(t, binding.AppliedGeneration)

	// Annotation changes do not affect membership, so the subscriber skips them.
	annotations := map[string]string{"note": "changed"}
	metadataPatch := toolsetschema.NewToolSetPatch()
	metadataPatch.Metadata.Annotations = &annotations
	_, err = r.service.UpdateToolSet(r.ctx, id, metadataPatch)
	require.NoError(t, err)
	require.Equal(t, []bool{false}, interesting(r.deliverToolSetChanges(t)))

	// Publication is a state change, and its delivery installs the primary on
	// the waiting binding.
	_, err = r.service.UpdateToolSetGeneration(r.ctx, id, 1, releasePatch(toolsetschema.ToolSetReleaseStatePrimary, nil))
	require.NoError(t, err)
	require.Equal(t, []bool{true}, interesting(r.deliverToolSetChanges(t)))
	binding, err = r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
	require.NoError(t, err)
	require.Equal(t, uint64(1), *binding.AppliedGeneration)

	// A selector change is a spec change, and its delivery removes the binding
	// of the connection that stopped matching.
	_, err = r.service.UpdateToolSet(r.ctx, id, selectorPatch(toolsetschema.ConnectionSelector{
		Namespace:   "root.team_a.**",
		MatchLabels: map[string]string{"provider": "crm"},
	}))
	require.NoError(t, err)
	require.Equal(t, []bool{true}, interesting(r.deliverToolSetChanges(t)))
	_, err = r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
	require.ErrorIs(t, err, database.ErrNotFound)

	// None of these writes queued a pass directly.
	require.Empty(t, r.enqueuedOfType(taskTypeReconcileToolSet))
}

// TestUpdateToolSetCombinedPatchReconcile covers one patch changing the selector
// and publishing a generation, which commit as separate writes.
func TestUpdateToolSetCombinedPatchReconcile(t *testing.T) {
	calendar := map[string]string{"provider": "calendar"}
	crm := map[string]string{"provider": "crm"}

	// combinedPatch selects crm connections and publishes a search-only generation.
	combinedPatch := func() *toolsetschema.ToolSetPatch {
		patch := releasePatch(toolsetschema.ToolSetReleaseStatePrimary, &toolsetschema.ToolSetDefinition{
			Source: toolsetschema.ToolSetSource{
				Explicit: &toolsetschema.ExplicitSource{Tools: []toolsetschema.ToolTemplate{toolTemplate("search")}},
			},
		})
		patch.Spec.ConnectionSelector = &toolsetschema.ConnectionSelector{MatchLabels: crm}
		return patch
	}

	t.Run("a pass after any commit installs the new primary", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
		r.deliverToolSetChanges(t)

		// The connection only matches once the patch's selector applies.
		connection := r.connection(t, "root.team_a", "crm", database.ConnectionStateConfigured, crm)
		r.deliverToolSetChanges(t)

		// Deliver every change as soon as its write commits, as the fastest
		// possible relay and worker would.
		delivering := &deliverOnCommitDB{DB: r.db, deliver: func() { r.deliverToolSetChanges(t) }}
		r.service.db = delivering
		updated, err := r.service.UpdateToolSet(r.ctx, id, combinedPatch())
		r.service.db = r.db
		require.NoError(t, err)
		require.Equal(t, uint64(2), updated.GetGeneration())
		require.Positive(t, delivering.deliveries)

		// The response shows the selector the patch wrote.
		require.Equal(t, crm, updated.GetResource().Spec.ConnectionSelector.MatchLabels)

		// No pass ran early enough to pin the connection to generation 1.
		binding, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.NoError(t, err)
		require.Equal(t, uint64(2), *binding.AppliedGeneration)
		require.Equal(t, "search", r.generatedTools(t, binding)[0].SourceKey)
	})

	t.Run("a competing selector update rolls back the publication", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
		matching := r.connection(t, "root.team_a", "calendar", database.ConnectionStateConfigured, calendar)
		r.deliverToolSetChanges(t)
		installed, err := r.db.GetToolSetBindingForConnection(r.ctx, id, matching.Id)
		require.NoError(t, err)

		// Another writer advances the selector revision after this patch read it
		// but before its release commits.
		r.service.db = &competingSelectorDB{DB: r.db, t: t}
		_, err = r.service.UpdateToolSet(r.ctx, id, combinedPatch())
		r.service.db = r.db
		require.ErrorIs(t, err, ErrToolSetConflict)

		// Nothing in the release committed: generation 1 is still primary and
		// no draft was created.
		primary, err := r.db.GetToolSetGenerationByState(r.ctx, id, toolsetschema.ToolSetReleaseStatePrimary)
		require.NoError(t, err)
		require.Equal(t, uint64(1), primary.Generation)
		_, err = r.db.GetToolSetGenerationByState(r.ctx, id, toolsetschema.ToolSetReleaseStateDraft)
		require.ErrorIs(t, err, database.ErrNotFound)

		// Delivering what did commit, the competing selector, keeps the
		// matching connection pinned to generation 1.
		r.deliverToolSetChanges(t)
		unchanged, err := r.db.GetToolSetBindingForConnection(r.ctx, id, matching.Id)
		require.NoError(t, err)
		require.Equal(t, installed.Epoch, unchanged.Epoch)
		require.Equal(t, uint64(1), *unchanged.AppliedGeneration)
	})
}

// deliverOnCommitDB runs deliver after each ToolSet write commits, so a test can
// see what a membership pass would do between the writes of one request.
type deliverOnCommitDB struct {
	database.DB
	deliver    func()
	deliveries int
}

// afterCommit delivers pending changes when the write it follows succeeded.
func (d *deliverOnCommitDB) afterCommit(err error) {
	if err == nil {
		d.deliveries++
		d.deliver()
	}
}

// UpdateToolSetMetadata commits through the real database, then delivers.
func (d *deliverOnCommitDB) UpdateToolSetMetadata(
	ctx context.Context,
	id apid.ID,
	name scommon.ResourceName,
	labels map[string]string,
	annotations map[string]string,
) (*database.ToolSet, error) {
	logical, err := d.DB.UpdateToolSetMetadata(ctx, id, name, labels, annotations)
	d.afterCommit(err)
	return logical, err
}

// UpdateToolSetConnectionSelector commits through the real database, then delivers.
func (d *deliverOnCommitDB) UpdateToolSetConnectionSelector(
	ctx context.Context,
	id apid.ID,
	expectedRevision uint64,
	selector toolsetschema.ConnectionSelector,
) (*database.ToolSet, error) {
	logical, err := d.DB.UpdateToolSetConnectionSelector(ctx, id, expectedRevision, selector)
	d.afterCommit(err)
	return logical, err
}

// CreateToolSetGeneration commits through the real database, then delivers.
func (d *deliverOnCommitDB) CreateToolSetGeneration(
	ctx context.Context,
	id apid.ID,
	definition encfield.EncryptedField,
) (*database.ToolSetGeneration, error) {
	row, err := d.DB.CreateToolSetGeneration(ctx, id, definition)
	d.afterCommit(err)
	return row, err
}

// UpdateToolSetGenerationDraft commits through the real database, then delivers.
func (d *deliverOnCommitDB) UpdateToolSetGenerationDraft(
	ctx context.Context,
	id apid.ID,
	generation uint64,
	expectedRevision uint64,
	definition encfield.EncryptedField,
) (*database.ToolSetGeneration, error) {
	row, err := d.DB.UpdateToolSetGenerationDraft(ctx, id, generation, expectedRevision, definition)
	d.afterCommit(err)
	return row, err
}

// PublishToolSetGeneration commits through the real database, then delivers.
func (d *deliverOnCommitDB) PublishToolSetGeneration(
	ctx context.Context,
	id apid.ID,
	generation uint64,
	expectedRevision uint64,
) (*database.ToolSetGeneration, error) {
	row, err := d.DB.PublishToolSetGeneration(ctx, id, generation, expectedRevision)
	d.afterCommit(err)
	return row, err
}

// WriteToolSetRelease commits through the real database, then delivers.
func (d *deliverOnCommitDB) WriteToolSetRelease(
	ctx context.Context,
	id apid.ID,
	w database.ToolSetReleaseWrite,
) (*database.ToolSetReleaseResult, error) {
	result, err := d.DB.WriteToolSetRelease(ctx, id, w)
	d.afterCommit(err)
	return result, err
}

// competingSelectorDB commits another selector update immediately before each
// release write, so the release carries a stale selector revision.
type competingSelectorDB struct {
	database.DB
	t *testing.T
}

// WriteToolSetRelease advances the selector revision, then writes the release.
func (d *competingSelectorDB) WriteToolSetRelease(
	ctx context.Context,
	id apid.ID,
	w database.ToolSetReleaseWrite,
) (*database.ToolSetReleaseResult, error) {
	logical, err := d.DB.GetToolSet(ctx, id)
	require.NoError(d.t, err)
	_, err = d.DB.UpdateToolSetConnectionSelector(ctx, id, logical.SelectorRevision, logical.ConnectionSelector)
	require.NoError(d.t, err)
	return d.DB.WriteToolSetRelease(ctx, id, w)
}

// TestReconcileToolSetCheckpoints covers saving and resuming a pass's progress.
func TestReconcileToolSetCheckpoints(t *testing.T) {
	calendar := map[string]string{"provider": "calendar"}

	// checkpointKey reads the key a pass over the ToolSet's current state uses.
	checkpointKey := func(t *testing.T, r *toolSetReconcileTest, id apid.ID) database.TaskCheckpointKey {
		t.Helper()
		logical, err := r.db.GetToolSet(r.ctx, id)
		require.NoError(t, err)
		membership, err := r.service.loadToolSetMembership(r.ctx, logical)
		require.NoError(t, err)
		return toolSetReconcileCheckpointKey(membership)
	}

	// saveProgress stores progress under key, as an interrupted pass would have.
	saveProgress := func(t *testing.T, r *toolSetReconcileTest, key database.TaskCheckpointKey, progress toolSetReconcileProgress) {
		t.Helper()
		checkpointer := database.NewTaskCheckpointer[toolSetReconcileProgress](r.db, key, toolSetReconcileCheckpointTTL)
		_, err := checkpointer.Load(r.ctx)
		require.NoError(t, err)
		require.NoError(t, checkpointer.Save(r.ctx, progress))
	}

	t.Run("each page is saved and a finished pass clears its progress", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		connection := r.connection(t, "root.team_a", "owner", database.ConnectionStateConfigured, calendar)
		id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
		key := checkpointKey(t, r, id)

		// Record each saved position while the pass runs.
		recorder := &checkpointRecordingDB{DB: r.db}
		r.service.db = recorder
		require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
		r.service.db = r.db

		// The additions page ended at the connection, then the removals page did.
		require.Equal(t, []toolSetReconcileProgress{
			{Phase: toolSetReconcilePhaseAdditions, After: connection.Id.String()},
			{Phase: toolSetReconcilePhaseRemovals, After: connection.Id.String()},
		}, recorder.saved)

		// Nothing is left behind once the walk finishes.
		_, err := r.db.GetTaskCheckpoint(r.ctx, key)
		require.ErrorIs(t, err, database.ErrNotFound)
	})

	t.Run("a pass resumes from saved progress", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
		connection := r.connection(t, "root.team_a", "owner", database.ConnectionStateConfigured, calendar)

		// An earlier run of this exact state already finished its additions walk.
		key := checkpointKey(t, r, id)
		saveProgress(t, r, key, toolSetReconcileProgress{Phase: toolSetReconcilePhaseRemovals})

		// Resuming skips the additions walk, so the connection is not bound here, and
		// the finished run clears the checkpoint.
		require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
		_, err := r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.ErrorIs(t, err, database.ErrNotFound)
		_, err = r.db.GetTaskCheckpoint(r.ctx, key)
		require.ErrorIs(t, err, database.ErrNotFound)

		// The next pass starts from the beginning and binds it.
		require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
		_, err = r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.NoError(t, err)
	})

	t.Run("progress through an older selector is ignored", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
		connection := r.connection(t, "root.team_a", "owner", database.ConnectionStateConfigured, map[string]string{"provider": "crm"})

		// Progress saved under the old selector says the additions walk was done.
		staleKey := checkpointKey(t, r, id)
		saveProgress(t, r, staleKey, toolSetReconcileProgress{Phase: toolSetReconcilePhaseRemovals})

		// Changing the selector gives the pass a new key, so it walks additions again.
		_, err := r.service.UpdateToolSet(r.ctx, id, selectorPatch(toolsetschema.ConnectionSelector{
			MatchLabels: map[string]string{"provider": "crm"},
		}))
		require.NoError(t, err)
		require.NotEqual(t, staleKey, checkpointKey(t, r, id))
		require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
		_, err = r.db.GetToolSetBindingForConnection(r.ctx, id, connection.Id)
		require.NoError(t, err)
	})

	t.Run("a pass that loses its checkpoint stops without failing", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
		r.connection(t, "root.team_a", "owner", database.ConnectionStateConfigured, calendar)

		// Every save conflicts, as if another pass for the same state took over.
		r.service.db = &checkpointRecordingDB{DB: r.db, conflict: true}
		require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	})
}

// checkpointRecordingDB records the progress each checkpoint save writes, and
// can instead fail every save as if another run held the checkpoint.
type checkpointRecordingDB struct {
	database.DB
	conflict bool
	saved    []toolSetReconcileProgress
}

// SaveTaskCheckpoint records the progress and writes it, or reports a conflict.
func (d *checkpointRecordingDB) SaveTaskCheckpoint(
	ctx context.Context,
	key database.TaskCheckpointKey,
	expectedRevision string,
	payload json.RawMessage,
	ttl time.Duration,
) (string, error) {
	if d.conflict {
		return "", database.ErrTaskCheckpointConflict
	}
	var progress toolSetReconcileProgress
	if err := json.Unmarshal(payload, &progress); err != nil {
		return "", err
	}
	d.saved = append(d.saved, progress)
	return d.DB.SaveTaskCheckpoint(ctx, key, expectedRevision, payload, ttl)
}

// TestReconcileToolSetTask covers payload handling in the asynq handler.
func TestReconcileToolSetTask(t *testing.T) {
	r := newToolSetReconcileTest(t)

	// Undecodable or empty payloads can never succeed, so they skip retries.
	err := r.service.reconcileToolSetTask(r.ctx, asynq.NewTask(taskTypeReconcileToolSet, []byte("{")))
	require.True(t, errors.Is(err, asynq.SkipRetry))
	err = r.service.reconcileToolSetTask(r.ctx, asynq.NewTask(taskTypeReconcileToolSet, []byte(`{}`)))
	require.True(t, errors.Is(err, asynq.SkipRetry))

	// A ToolSet deleted before the task ran is a successful no-op.
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	require.NoError(t, r.db.DeleteToolSet(r.ctx, id))
	task, err := newReconcileToolSetTask(id)
	require.NoError(t, err)
	require.NoError(t, r.service.reconcileToolSetTask(r.ctx, task))
}

// TestGeneratedToolName checks generated names stay valid, stable, and distinct.
func TestGeneratedToolName(t *testing.T) {
	toolSetId := apid.New(apid.PrefixToolSet)
	connectionId := apid.New(apid.PrefixConnection)
	long := scommon.ResourceName(strings.Repeat("a", 40) + "-" + strings.Repeat("b", 22))

	name := generatedToolName("calendar-tools", "list", toolSetId, connectionId, "list")
	require.NoError(t, name.Validate())
	require.True(t, strings.HasPrefix(string(name), "calendar-tools-list-"))

	// The same identity always produces the same name.
	require.Equal(t, name, generatedToolName("calendar-tools", "list", toolSetId, connectionId, "list"))

	// A template with no name falls back to the ToolSet stem.
	require.True(t, strings.HasPrefix(string(generatedToolName("calendar-tools", "", toolSetId, connectionId, "list")), "calendar-tools-"))

	// Maximum-length inputs are truncated to a valid name, including when the cut
	// lands on a separator.
	require.NoError(t, generatedToolName(long, long, toolSetId, connectionId, "list").Validate())

	// Each part of the logical identity distinguishes the name.
	require.NotEqual(t, name, generatedToolName("calendar-tools", "list", toolSetId, connectionId, "other"))
	require.NotEqual(t, name, generatedToolName("calendar-tools", "list", toolSetId, apid.New(apid.PrefixConnection), "list"))
	require.NotEqual(t, name, generatedToolName("calendar-tools", "list", apid.New(apid.PrefixToolSet), connectionId, "list"))
}
