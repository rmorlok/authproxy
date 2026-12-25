package database

import (
	"context"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/stretchr/testify/require"
)

// Aspect shorthands for the expectations below.
const (
	aCreated     = ResourceChangeAspectCreated
	aState       = ResourceChangeAspectState
	aLabels      = ResourceChangeAspectLabels
	aSpec        = ResourceChangeAspectSpec
	aDeleted     = ResourceChangeAspectDeleted
	aAnnotations = ResourceChangeAspectAnnotations
	aMembership  = ResourceChangeAspectMembership
)

// changeOf builds the change a write is expected to record.
func changeOf(kind ResourceChangeKind, id apid.ID, namespace string, aspects ResourceChangeAspects) ResourceChangeRecord {
	return ResourceChangeRecord{Kind: kind, ResourceId: id, Namespace: namespace, Aspects: aspects}
}

// drainChanges claims and publishes every pending change in s's outbox and
// returns the records of the given kind in id order.
func drainChanges(t *testing.T, ctx context.Context, s *service, kind ResourceChangeKind) []ResourceChangeRecord {
	t.Helper()
	claim, err := s.ClaimResourceChanges(ctx, 1000, time.Minute)
	require.NoError(t, err)
	_, err = s.MarkResourceChangesPublished(ctx, claim)
	require.NoError(t, err)

	var records []ResourceChangeRecord
	for _, change := range claim.Changes {
		if change.Kind == kind {
			records = append(records, change.ResourceChangeRecord)
		}
	}
	return records
}

// TestEveryResourceKindRecordsChanges checks that each kind of resource
// records the same changes for the same kinds of writes, whether or not a
// subscriber watches that kind: create, state, spec (including renames),
// labels, annotations and delete. Writes that change nothing record nothing.
func TestEveryResourceKindRecordsChanges(t *testing.T) {
	t.Run("actor", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		drain := func() []ResourceChangeRecord { return drainChanges(t, f.ctx, f.s, ResourceChangeKindActor) }
		id := apid.New(apid.PrefixActor)
		at := func(aspects ResourceChangeAspects) ResourceChangeRecord {
			return changeOf(ResourceChangeKindActor, id, "root.team", aspects)
		}

		// Creating an actor records its creation with its first labels.
		require.NoError(t, f.s.CreateActor(f.ctx, &Actor{Id: id, Namespace: "root.team", ExternalId: "ext-1"}))
		require.Equal(t, []ResourceChangeRecord{at(aCreated | aLabels)}, drain())

		// An upsert that only changes labels records labels alone; upserting
		// the same data again records nothing.
		upsert := &Actor{Id: id, Namespace: "root.team", ExternalId: "ext-1", Labels: Labels{"team": "a"}}
		_, err := f.s.UpsertActor(f.ctx, upsert)
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aLabels)}, drain())
		_, err = f.s.UpsertActor(f.ctx, upsert)
		require.NoError(t, err)
		require.Empty(t, drain())

		// An upsert that only changes annotations records annotations alone.
		upsert.Annotations = Annotations{"source": "jwt"}
		_, err = f.s.UpsertActor(f.ctx, upsert)
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aAnnotations)}, drain())

		// Changing a definition field, such as permissions, records spec.
		upsert.Permissions = []aschema.Permission{{Namespace: "root.team", Resources: []string{"connections"}, Verbs: []string{"list"}}}
		_, err = f.s.UpsertActor(f.ctx, upsert)
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aSpec)}, drain())

		// A rename, a label write and an annotation write each record their
		// aspects; repeating the annotation write records nothing.
		_, err = f.s.UpdateActorName(f.ctx, id, "renamed")
		require.NoError(t, err)
		_, err = f.s.PutActorLabels(f.ctx, id, map[string]string{"tier": "gold"})
		require.NoError(t, err)
		_, err = f.s.PutActorAnnotations(f.ctx, id, map[string]string{"note": "x"})
		require.NoError(t, err)
		_, err = f.s.PutActorAnnotations(f.ctx, id, map[string]string{"note": "x"})
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aSpec | aLabels), at(aLabels), at(aAnnotations)}, drain())

		// Deleting records the deletion once.
		require.NoError(t, f.s.DeleteActor(f.ctx, id))
		require.NoError(t, f.s.DeleteActor(f.ctx, id))
		require.Equal(t, []ResourceChangeRecord{at(aDeleted)}, drain())
	})

	t.Run("key", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		drain := func() []ResourceChangeRecord { return drainChanges(t, f.ctx, f.s, ResourceChangeKindKey) }
		id := apid.New(apid.PrefixKey)
		at := func(aspects ResourceChangeAspects) ResourceChangeRecord {
			return changeOf(ResourceChangeKindKey, id, "root.team", aspects)
		}

		// Creating a key records its creation with its first labels.
		require.NoError(t, f.s.CreateKey(f.ctx, &Key{Id: id, Namespace: "root.team", State: KeyStateActive}))
		require.Equal(t, []ResourceChangeRecord{at(aCreated | aLabels)}, drain())

		// A aState change records once; setting the same aState records nothing.
		require.NoError(t, f.s.SetKeyState(f.ctx, id, KeyStateDisabled))
		require.NoError(t, f.s.SetKeyState(f.ctx, id, KeyStateDisabled))
		require.Equal(t, []ResourceChangeRecord{at(aState)}, drain())

		// Replacing the key data is a aSpec change; re-encrypting the same data
		// is bookkeeping and records nothing.
		data := &encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "k"}
		_, err := f.s.UpdateKey(f.ctx, id, map[string]interface{}{"encrypted_key_data": data})
		require.NoError(t, err)
		_, err = f.s.UpdateKey(f.ctx, id, map[string]interface{}{"encrypted_key_data": data, "encrypted_at": changeTestNow})
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aSpec)}, drain())

		// A rename, a label write and an annotation replacement each record
		// their aspects.
		_, err = f.s.UpdateKeyName(f.ctx, id, "renamed")
		require.NoError(t, err)
		_, err = f.s.PutKeyLabels(f.ctx, id, map[string]string{"tier": "gold"})
		require.NoError(t, err)
		_, err = f.s.UpdateKeyAnnotations(f.ctx, id, map[string]string{"note": "x"})
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aSpec | aLabels), at(aLabels), at(aAnnotations)}, drain())

		// Deleting records the deletion.
		require.NoError(t, f.s.DeleteKey(f.ctx, id))
		require.Equal(t, []ResourceChangeRecord{at(aDeleted)}, drain())
	})

	t.Run("rate limit", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		drain := func() []ResourceChangeRecord { return drainChanges(t, f.ctx, f.s, ResourceChangeKindRateLimit) }
		id := apid.New(apid.PrefixRateLimit)
		at := func(aspects ResourceChangeAspects) ResourceChangeRecord {
			return changeOf(ResourceChangeKindRateLimit, id, "root", aspects)
		}

		// Creating a rate limit records its creation with its first labels.
		require.NoError(t, f.s.CreateRateLimit(f.ctx, &RateLimit{
			Id:         id,
			Namespace:  "root",
			Definition: validDef(),
			Labels:     Labels{"team": "a"},
		}))
		require.Equal(t, []ResourceChangeRecord{at(aCreated | aLabels)}, drain())

		// Definition, name, label and annotation writes each record their
		// aspects; deleting an absent label records nothing.
		_, err := f.s.UpdateRateLimitDefinition(f.ctx, id, validDef())
		require.NoError(t, err)
		_, err = f.s.UpdateRateLimitName(f.ctx, id, "renamed")
		require.NoError(t, err)
		_, err = f.s.DeleteRateLimitLabels(f.ctx, id, []string{"team"})
		require.NoError(t, err)
		_, err = f.s.DeleteRateLimitLabels(f.ctx, id, []string{"absent"})
		require.NoError(t, err)
		_, err = f.s.PutRateLimitAnnotations(f.ctx, id, map[string]string{"note": "x"})
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aSpec), at(aSpec | aLabels), at(aLabels), at(aAnnotations)}, drain())

		// Deleting records the deletion; a second delete finds nothing.
		require.NoError(t, f.s.DeleteRateLimit(f.ctx, id))
		require.ErrorIs(t, f.s.DeleteRateLimit(f.ctx, id), ErrNotFound)
		require.Equal(t, []ResourceChangeRecord{at(aDeleted)}, drain())
	})

	t.Run("namespace", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		drain := func() []ResourceChangeRecord { return drainChanges(t, f.ctx, f.s, ResourceChangeKindNamespace) }
		at := func(path string, aspects ResourceChangeAspects) ResourceChangeRecord {
			return changeOf(ResourceChangeKindNamespace, apid.Nil, path, aspects)
		}

		// Creating namespaces, directly or as missing ancestors, records each
		// creation; ensuring an existing path records nothing.
		require.NoError(t, f.s.CreateNamespace(f.ctx, &Namespace{Path: "root.ns"}))
		require.NoError(t, f.s.EnsureNamespaceByPath(f.ctx, "root.ns.a.b"))
		require.NoError(t, f.s.EnsureNamespaceByPath(f.ctx, "root.ns.a.b"))
		require.Equal(t, []ResourceChangeRecord{
			at("root.ns", aCreated|aLabels),
			at("root.ns.a", aCreated|aLabels),
			at("root.ns.a.b", aCreated|aLabels),
		}, drain())

		// A aState change records once, the encryption key is aSpec, and an
		// annotation write records annotations.
		require.NoError(t, f.s.SetNamespaceState(f.ctx, "root.ns.a.b", NamespaceStateDestroying))
		require.NoError(t, f.s.SetNamespaceState(f.ctx, "root.ns.a.b", NamespaceStateDestroying))
		_, err := f.s.SetNamespaceKeyId(f.ctx, "root.ns", nil)
		require.NoError(t, err)
		_, err = f.s.PutNamespaceAnnotations(f.ctx, "root.ns", map[string]string{"note": "x"})
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{
			at("root.ns.a.b", aState),
			at("root.ns", aSpec),
			at("root.ns", aAnnotations),
		}, drain())

		// Deleting records the deletion once.
		require.NoError(t, f.s.DeleteNamespace(f.ctx, "root.ns.a.b"))
		require.NoError(t, f.s.DeleteNamespace(f.ctx, "root.ns.a.b"))
		require.Equal(t, []ResourceChangeRecord{at("root.ns.a.b", aDeleted)}, drain())
	})

	t.Run("connector", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		drain := func() []ResourceChangeRecord { return drainChanges(t, f.ctx, f.s, ResourceChangeKindConnector) }
		id := apid.New(apid.PrefixConnector)
		at := func(aspects ResourceChangeAspects) ResourceChangeRecord {
			return changeOf(ResourceChangeKindConnector, id, "root.team", aspects)
		}

		// The first generation creates the logical connector.
		require.NoError(t, f.s.UpsertConnectorGeneration(f.ctx, &ConnectorWithDefinition{
			Id:                  id,
			Generation:          1,
			Namespace:           "root.team",
			GenerationState:     ConnectorGenerationStateDraft,
			EncryptedDefinition: encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "d"},
		}))
		require.Equal(t, []ResourceChangeRecord{at(aCreated | aLabels)}, drain())

		// A generation aState change is the connector's aState, and annotations
		// record annotations.
		require.NoError(t, f.s.SetConnectorGenerationState(f.ctx, id, 1, ConnectorGenerationStatePrimary))
		_, err := f.s.UpdateConnectorAnnotations(f.ctx, id, map[string]string{"note": "x"})
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aState), at(aAnnotations)}, drain())

		// Upserting a new draft generation changes only the definition;
		// upserting it again as primary promotes it, so it also changes state.
		generation2 := &ConnectorWithDefinition{
			Id:                  id,
			Generation:          2,
			Namespace:           "root.team",
			GenerationState:     ConnectorGenerationStateDraft,
			EncryptedDefinition: encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "d2"},
		}
		require.NoError(t, f.s.UpsertConnectorGeneration(f.ctx, generation2))
		generation2.GenerationState = ConnectorGenerationStatePrimary
		require.NoError(t, f.s.UpsertConnectorGeneration(f.ctx, generation2))
		require.Equal(t, []ResourceChangeRecord{at(aSpec), at(aSpec | aState)}, drain())

		// Demoting the last primary changes availability once, even on retry.
		require.NoError(t, f.s.SetConnectorGenerationState(f.ctx, id, 2, ConnectorGenerationStateActive))
		require.NoError(t, f.s.SetConnectorGenerationState(f.ctx, id, 2, ConnectorGenerationStateActive))
		require.Equal(t, []ResourceChangeRecord{at(aState)}, drain())

		// Creating a new draft reopens the archived connector for editing.
		// Publish it with an upsert and confirm both changes are reported.
		next := testConnectorWithDefinition(id, "root.team", "", 3)
		require.NoError(t, f.s.UpsertConnectorGeneration(f.ctx, next))
		require.Equal(t, ConnectorStateDraft, next.State)
		next.GenerationState = ConnectorGenerationStatePrimary
		require.NoError(t, f.s.UpsertConnectorGeneration(f.ctx, next))
		require.Equal(t, ConnectorStateActive, next.State)
		require.Equal(t, []ResourceChangeRecord{at(aSpec | aState), at(aSpec | aState)}, drain())

		// Deleting records the deletion.
		require.NoError(t, f.s.DeleteConnector(f.ctx, id))
		require.Equal(t, []ResourceChangeRecord{at(aDeleted)}, drain())

		// Preparation retires multiple generations with one logical State event.
		id = apid.New(apid.PrefixConnector)
		primary := testConnectorWithDefinition(id, "root.team", "", 1)
		primary.GenerationState = ConnectorGenerationStatePrimary
		require.NoError(t, f.s.UpsertConnectorGeneration(f.ctx, primary))
		require.NoError(t, f.s.UpsertConnectorGeneration(f.ctx, testConnectorWithDefinition(id, "root.team", "", 2)))
		drain()
		require.NoError(t, f.s.PrepareConnectorDestroy(f.ctx, id))
		require.NoError(t, f.s.PrepareConnectorDestroy(f.ctx, id))
		require.Equal(t, []ResourceChangeRecord{at(aState)}, drain())

		// Archiving and committing destruction also record only actual transitions.
		for range 2 {
			require.NoError(t, f.s.SetConnectorGenerationState(f.ctx, id, 1, ConnectorGenerationStateArchived))
		}
		for range 2 {
			require.NoError(t, f.s.FinalizeConnectorDestroy(f.ctx, id))
		}
		require.Equal(t, []ResourceChangeRecord{at(aState), at(aDeleted)}, drain())
	})

	t.Run("connection status, configuration and annotations", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		drain := func() []ResourceChangeRecord { return drainChanges(t, f.ctx, f.s, ResourceChangeKindConnection) }
		at := func(aspects ResourceChangeAspects) ResourceChangeRecord {
			return changeOf(ResourceChangeKindConnection, f.conn, "root.team", aspects)
		}

		// Health changes record state once.
		require.NoError(t, f.s.SetConnectionHealthState(f.ctx, f.conn, ConnectionHealthStateUnhealthy))
		require.NoError(t, f.s.SetConnectionHealthState(f.ctx, f.conn, ConnectionHealthStateUnhealthy))
		require.Equal(t, []ResourceChangeRecord{at(aState)}, drain())

		// Clearing a setup error that is already empty, as reauthorization
		// does, records nothing; setting one records state once.
		require.NoError(t, f.s.SetConnectionSetupError(f.ctx, f.conn, nil))
		setupError := "failed"
		require.NoError(t, f.s.SetConnectionSetupError(f.ctx, f.conn, &setupError))
		require.NoError(t, f.s.SetConnectionSetupError(f.ctx, f.conn, &setupError))
		require.Equal(t, []ResourceChangeRecord{at(aState)}, drain())

		// Setup steps likewise record only real changes, including clearing.
		step := cschema.SetupStepVerifyFailed
		require.NoError(t, f.s.SetConnectionSetupStep(f.ctx, f.conn, nil))
		require.NoError(t, f.s.SetConnectionSetupStep(f.ctx, f.conn, &step))
		require.NoError(t, f.s.SetConnectionSetupStep(f.ctx, f.conn, &step))
		require.NoError(t, f.s.SetConnectionSetupStep(f.ctx, f.conn, nil))
		require.Equal(t, []ResourceChangeRecord{at(aState), at(aState)}, drain())

		// Configuration records a spec change. Repeating the annotation update records no change.
		require.NoError(t, f.s.SetConnectionEncryptedConfiguration(f.ctx, f.conn,
			&encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "c"}))
		_, err := f.s.UpdateConnectionAnnotations(f.ctx, f.conn, map[string]string{"note": "x"})
		require.NoError(t, err)
		_, err = f.s.UpdateConnectionAnnotations(f.ctx, f.conn, map[string]string{"note": "x"})
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aSpec), at(aAnnotations)}, drain())

		// Writes to a missing connection report it and record nothing.
		require.ErrorIs(t, f.s.SetConnectionSetupError(f.ctx, apid.New(apid.PrefixConnection), nil), ErrNotFound)
		require.Empty(t, drain())
	})

	t.Run("toolset", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		drain := func() []ResourceChangeRecord { return drainChanges(t, f.ctx, f.s, ResourceChangeKindToolSet) }
		toolSet := toolSetForDatabaseTest("root.team", "tools")
		at := func(aspects ResourceChangeAspects) ResourceChangeRecord {
			return changeOf(ResourceChangeKindToolSet, toolSet.Id, "root.team", aspects)
		}

		// Creating a ToolSet records its creation with its first labels.
		require.NoError(t, f.s.CreateToolSet(f.ctx, toolSet))
		require.Equal(t, []ResourceChangeRecord{at(aCreated | aLabels)}, drain())

		// A selector-only release records one spec change without creating a generation.
		selectorRelease, err := f.s.WriteToolSetRelease(f.ctx, toolSet.Id, ToolSetReleaseWrite{
			Selector:                 &toolSet.ConnectionSelector,
			ExpectedSelectorRevision: toolSet.SelectorRevision,
		})
		require.NoError(t, err)
		require.Nil(t, selectorRelease.Generation)
		require.Equal(t, []ResourceChangeRecord{at(aSpec)}, drain())

		// A metadata write records what it changed, and repeating it records nothing.
		_, err = f.s.UpdateToolSetMetadata(f.ctx, toolSet.Id, "renamed", nil, map[string]string{"note": "x"})
		require.NoError(t, err)
		_, err = f.s.UpdateToolSetMetadata(f.ctx, toolSet.Id, "renamed", nil, map[string]string{"note": "x"})
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aSpec | aLabels | aAnnotations)}, drain())

		// Creating and editing a draft generation change the definition;
		// publishing it changes which generation is primary.
		definition := encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "d"}
		draft, err := f.s.CreateToolSetGeneration(f.ctx, toolSet.Id, definition)
		require.NoError(t, err)
		draft, err = f.s.UpdateToolSetGenerationDraft(f.ctx, toolSet.Id, draft.Generation, draft.Revision, definition)
		require.NoError(t, err)
		published, err := f.s.PublishToolSetGeneration(f.ctx, toolSet.Id, draft.Generation, draft.Revision)
		require.NoError(t, err)
		require.Equal(t, toolsetschema.ToolSetReleaseStatePrimary, published.State)
		require.Equal(t, []ResourceChangeRecord{at(aSpec), at(aSpec), at(aState)}, drain())

		// A release write replacing the selector, creating a draft and
		// publishing it commits together and records one change.
		current, err := f.s.GetToolSet(f.ctx, toolSet.Id)
		require.NoError(t, err)
		release, err := f.s.WriteToolSetRelease(f.ctx, toolSet.Id, ToolSetReleaseWrite{
			Selector:                 &current.ConnectionSelector,
			ExpectedSelectorRevision: current.SelectorRevision,
			NewDraftDefinition:       &definition,
			Publish:                  true,
		})
		require.NoError(t, err)
		require.Equal(t, current.SelectorRevision+1, release.ToolSet.SelectorRevision)
		require.Equal(t, toolsetschema.ToolSetReleaseStatePrimary, release.Generation.State)
		require.Equal(t, []ResourceChangeRecord{at(aSpec | aState)}, drain())

		// A stale selector revision rolls the whole release back: no draft is
		// created and nothing is recorded.
		_, err = f.s.WriteToolSetRelease(f.ctx, toolSet.Id, ToolSetReleaseWrite{
			Selector:                 &current.ConnectionSelector,
			ExpectedSelectorRevision: current.SelectorRevision,
			NewDraftDefinition:       &definition,
			Publish:                  true,
		})
		require.ErrorIs(t, err, ErrToolSetSelectorRevisionConflict)
		_, err = f.s.GetToolSetGenerationByState(f.ctx, toolSet.Id, toolsetschema.ToolSetReleaseStateDraft)
		require.ErrorIs(t, err, ErrNotFound)
		primary, err := f.s.GetToolSetGenerationByState(f.ctx, toolSet.Id, toolsetschema.ToolSetReleaseStatePrimary)
		require.NoError(t, err)
		require.Equal(t, release.Generation.Generation, primary.Generation)
		require.Empty(t, drain())

		// Deleting records the deletion.
		require.NoError(t, f.s.DeleteToolSet(f.ctx, toolSet.Id))
		require.Equal(t, []ResourceChangeRecord{at(aDeleted)}, drain())
	})

	t.Run("standalone tool", func(t *testing.T) {
		ctx, db, tool, revision := standaloneToolForTest(t)
		s := db.(*service)
		at := func(aspects ResourceChangeAspects) ResourceChangeRecord {
			return changeOf(ResourceChangeKindTool, tool.Id, tool.Namespace, aspects)
		}

		// The fixture's create recorded the Tool's creation.
		require.Equal(t, []ResourceChangeRecord{at(aCreated | aLabels)}, drainChanges(t, ctx, s, ResourceChangeKindTool))

		// Every update installs a revision, so it is aSpec, plus what else it
		// changed.
		tool.Annotations = Annotations{"note": "x"}
		_, err := db.UpdateStandaloneTool(ctx, tool, revision.Revision, revision.EncryptedDefinition, revision.DefinitionDigest)
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(aSpec | aAnnotations)}, drainChanges(t, ctx, s, ResourceChangeKindTool))

		// Deleting records the deletion.
		require.NoError(t, db.DeleteStandaloneTool(ctx, tool.Id, tool.ActiveRevision))
		require.Equal(t, []ResourceChangeRecord{at(aDeleted)}, drainChanges(t, ctx, s, ResourceChangeKindTool))
	})

	t.Run("toolset binding membership", func(t *testing.T) {
		ctx, db, toolSet, connection := toolSetBindingParentsForTest(t)
		s := db.(*service)
		drain := func() []ResourceChangeRecord { return drainChanges(t, ctx, s, ResourceChangeKindConnection) }
		membershipChange := changeOf(ResourceChangeKindConnection, connection.Id, connection.Namespace, aMembership)
		drain()

		// A binding is not a resource, so creating one records a Membership
		// change on its connection.
		binding, err := db.CreateToolSetBinding(ctx, toolSet.Id, connection.Id, toolSet.SelectorRevision)
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{membershipChange}, drain())

		// A rejected creation, here a duplicate of the live binding, records nothing.
		_, err = db.CreateToolSetBinding(ctx, toolSet.Id, connection.Id, toolSet.SelectorRevision)
		require.ErrorIs(t, err, ErrDuplicate)
		require.Empty(t, drain())

		// A rejected removal, while the connection still matches, records nothing.
		require.ErrorIs(t,
			db.DeleteToolSetBinding(ctx, binding.Id, binding.Epoch, toolSet.SelectorRevision),
			ErrToolSetBindingMembershipConflict)
		require.Empty(t, drain())

		// Once the connection is deleted, cleanup removes the binding, which
		// records Membership on the deleted connection after its Deleted change.
		require.NoError(t, db.DeleteConnection(ctx, connection.Id))
		require.NoError(t, db.DeleteToolSetBinding(ctx, binding.Id, binding.Epoch, 0))
		changes := drain()
		require.Equal(t, membershipChange, changes[len(changes)-1])
		require.Contains(t, changes, changeOf(ResourceChangeKindConnection, connection.Id, connection.Namespace, aDeleted))
	})

	t.Run("tools installed by a toolset binding", func(t *testing.T) {
		f := explicitInventoryForTest(t, 2)
		s := f.db.(*service)
		drainChanges(t, f.ctx, s, ResourceChangeKindTool)
		first, second := f.request.Tools[0].Tool, f.request.Tools[1].Tool
		at := func(tool Tool, aspects ResourceChangeAspects) ResourceChangeRecord {
			return changeOf(ResourceChangeKindTool, tool.Id, tool.Namespace, aspects)
		}

		// Installing an inventory creates each Tool.
		installed, err := f.db.InstallExplicitToolSetInventory(f.ctx, f.request)
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{
			at(first, aCreated|aLabels),
			at(second, aCreated|aLabels),
		}, drainChanges(t, f.ctx, s, ResourceChangeKindTool))

		// Replacing it with only the first Tool updates that one and deletes
		// the other.
		replacement := copyInventoryForTest(f.request)
		replacement.Tools = replacement.Tools[:1]
		replacement.ExpectedEpoch = installed.Epoch
		installed, err = f.db.ReplaceExplicitToolSetInventory(f.ctx, replacement, *installed.AppliedGeneration)
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{
			at(first, aSpec),
			at(second, aDeleted),
		}, drainChanges(t, f.ctx, s, ResourceChangeKindTool))

		// Removing the binding, once the connection no longer matches,
		// deletes the Tools it still installed.
		_, err = f.db.UpdateConnectionLabels(f.ctx, f.connection.Id, map[string]string{"env": "dev"})
		require.NoError(t, err)
		require.NoError(t, f.db.DeleteToolSetBinding(f.ctx, f.binding.Id, installed.Epoch, 1))
		require.Equal(t, []ResourceChangeRecord{at(first, aDeleted)}, drainChanges(t, f.ctx, s, ResourceChangeKindTool))
	})

	t.Run("tools removed by a purge", func(t *testing.T) {
		f := explicitInventoryForTest(t, 2)
		s := f.db.(*service)
		first, second := f.request.Tools[0].Tool, f.request.Tools[1].Tool
		at := func(tool Tool, aspects ResourceChangeAspects) ResourceChangeRecord {
			return changeOf(ResourceChangeKindTool, tool.Id, tool.Namespace, aspects)
		}

		// Install two Tools, then retire the second through a replacement, so
		// it already recorded its deletion.
		installed, err := f.db.InstallExplicitToolSetInventory(f.ctx, f.request)
		require.NoError(t, err)
		replacement := copyInventoryForTest(f.request)
		replacement.Tools = replacement.Tools[:1]
		replacement.ExpectedEpoch = installed.Epoch
		_, err = f.db.ReplaceExplicitToolSetInventory(f.ctx, replacement, *installed.AppliedGeneration)
		require.NoError(t, err)
		require.Contains(t, drainChanges(t, f.ctx, s, ResourceChangeKindTool), at(second, aDeleted))

		// Soft-deleting the connection leaves its first Tool live.
		require.NoError(t, f.db.DeleteConnection(f.ctx, f.connection.Id))
		drainChanges(t, f.ctx, s, ResourceChangeKindTool)

		// Purging the connection cascades onto its Tools: the live one records
		// its deletion, and the already deleted one records nothing more.
		_, err = f.db.PurgeSoftDeletedRecords(f.ctx, time.Now().Add(24*time.Hour))
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{at(first, aDeleted)}, drainChanges(t, f.ctx, s, ResourceChangeKindTool))
	})
}
