package database

import (
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/stretchr/testify/require"
)

// namespaceRecord builds the labels change a namespace write is expected to
// record. Namespaces are keyed by path, so the record has no resource id.
func namespaceRecord(path string) ResourceChangeRecord {
	return ResourceChangeRecord{
		Kind:      ResourceChangeKindNamespace,
		Namespace: path,
		Aspects:   ResourceChangeAspectLabels,
	}
}

// connectorRecord builds the labels change a connector write is expected to
// record.
func connectorRecord(id apid.ID, namespace string) ResourceChangeRecord {
	return ResourceChangeRecord{
		Kind:       ResourceChangeKindConnector,
		ResourceId: id,
		Namespace:  namespace,
		Aspects:    ResourceChangeAspectLabels,
	}
}

// TestNamespaceLabelWritesRecordChanges checks each namespace label write
// records a namespace labels change when the effective labels change, and
// nothing when they don't.
func TestNamespaceLabelWritesRecordChanges(t *testing.T) {
	f := newConnectionChangeFixture(t)

	// Replacing, adding and removing labels each record one change.
	_, err := f.s.UpdateNamespaceLabels(f.ctx, "root.team", map[string]string{"tier": "pro"})
	require.NoError(t, err)
	require.Equal(t, []ResourceChangeRecord{namespaceRecord("root.team")}, f.drain(t))

	_, err = f.s.PutNamespaceLabels(f.ctx, "root.team", map[string]string{"region": "us"})
	require.NoError(t, err)
	require.Equal(t, []ResourceChangeRecord{namespaceRecord("root.team")}, f.drain(t))

	_, err = f.s.DeleteNamespaceLabels(f.ctx, "root.team", []string{"region"})
	require.NoError(t, err)
	require.Equal(t, []ResourceChangeRecord{namespaceRecord("root.team")}, f.drain(t))

	// The same writes leaving the labels as they are record nothing.
	_, err = f.s.UpdateNamespaceLabels(f.ctx, "root.team", map[string]string{"tier": "pro"})
	require.NoError(t, err)
	_, err = f.s.PutNamespaceLabels(f.ctx, "root.team", map[string]string{"tier": "pro"})
	require.NoError(t, err)
	_, err = f.s.DeleteNamespaceLabels(f.ctx, "root.team", []string{"absent"})
	require.NoError(t, err)
	require.Empty(t, f.drain(t))
}

// TestConnectorLabelWritesRecordChanges checks every connector write that can
// change its effective labels records a connector labels change, and that
// writes leaving them as they are record nothing.
func TestConnectorLabelWritesRecordChanges(t *testing.T) {
	t.Run("label replacement", func(t *testing.T) {
		f := newConnectionChangeFixture(t)

		// New user labels record a change; the same labels again do not.
		_, err := f.s.UpdateConnectorLabels(f.ctx, f.connectorId, map[string]string{"type": "mail"})
		require.NoError(t, err)
		require.Equal(t, []ResourceChangeRecord{connectorRecord(f.connectorId, "root.team")}, f.drain(t))

		_, err = f.s.UpdateConnectorLabels(f.ctx, f.connectorId, map[string]string{"type": "mail"})
		require.NoError(t, err)
		require.Empty(t, f.drain(t))
	})

	t.Run("rename records labels because the name is a label", func(t *testing.T) {
		f := newConnectionChangeFixture(t)

		// A new name changes the implicit name label; the same name does not.
		require.NoError(t, f.s.UpdateConnectorName(f.ctx, f.connectorId, "renamed-connector"))
		require.Equal(t, []ResourceChangeRecord{connectorRecord(f.connectorId, "root.team")}, f.drain(t))

		require.NoError(t, f.s.UpdateConnectorName(f.ctx, f.connectorId, "renamed-connector"))
		require.Empty(t, f.drain(t))
	})

	t.Run("generation upsert", func(t *testing.T) {
		f := newConnectionChangeFixture(t)
		upsert := func(labels Labels) {
			t.Helper()
			require.NoError(t, f.s.UpsertConnectorGeneration(f.ctx, &ConnectorWithDefinition{
				Id:                  f.connectorId,
				Generation:          1,
				Namespace:           "root.team",
				State:               ConnectorGenerationStateDraft,
				Labels:              labels,
				EncryptedDefinition: encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "d2"},
			}))
		}

		// Upserting a generation with new labels updates the logical connector
		// and records its change.
		upsert(Labels{"type": "mail"})
		require.Equal(t, []ResourceChangeRecord{connectorRecord(f.connectorId, "root.team")}, f.drain(t))

		// The same labels, or none at all, leave the connector's labels alone.
		upsert(Labels{"type": "mail"})
		upsert(nil)
		require.Empty(t, f.drain(t))
	})
}

// TestNamespaceLabelPropagationByLevel checks the one-level walk the namespace
// label subscriber runs: it refreshes the namespace's own resources and child
// namespaces, and leaves grandchildren to the changes the children record.
func TestNamespaceLabelPropagationByLevel(t *testing.T) {
	f := newConnectionChangeFixture(t)
	for _, path := range []string{"root.team.sub", "root.team.sub.leaf"} {
		require.NoError(t, f.s.CreateNamespace(f.ctx, &Namespace{Path: path, State: NamespaceStateActive}))
	}
	leafConn := apid.New(apid.PrefixConnection)
	f.create(t, leafConn, "root.team.sub.leaf")
	f.drain(t)

	// Relabel root.team, which records its own change.
	_, err := f.s.UpdateNamespaceLabels(f.ctx, "root.team", map[string]string{"tier": "pro"})
	require.NoError(t, err)
	require.Equal(t, []ResourceChangeRecord{namespaceRecord("root.team")}, f.drain(t))

	// One level from root.team refreshes its connections and connector and its
	// child namespace, but nothing below the child.
	require.NoError(t, f.s.RefreshNamespaceLabelsCarryForwardLevel(f.ctx, "root.team"))
	require.ElementsMatch(t, []ResourceChangeRecord{
		connectionRecord(f.conn, "root.team", ResourceChangeAspectLabels),
		connectionRecord(f.peer, "root.team", ResourceChangeAspectLabels),
		connectorRecord(f.connectorId, "root.team"),
		namespaceRecord("root.team.sub"),
	}, f.drain(t))

	// Following each recorded namespace change, as the subscriber would,
	// reaches the leaf namespace and then the connection inside it.
	require.NoError(t, f.s.RefreshNamespaceLabelsCarryForwardLevel(f.ctx, "root.team.sub"))
	require.Equal(t, []ResourceChangeRecord{namespaceRecord("root.team.sub.leaf")}, f.drain(t))

	require.NoError(t, f.s.RefreshNamespaceLabelsCarryForwardLevel(f.ctx, "root.team.sub.leaf"))
	require.Equal(t, []ResourceChangeRecord{
		connectionRecord(leafConn, "root.team.sub.leaf", ResourceChangeAspectLabels),
	}, f.drain(t))

	leaf, err := f.s.GetConnection(f.ctx, leafConn)
	require.NoError(t, err)
	require.Equal(t, "pro", leaf.Labels["apxy/ns/tier"])

	// With everything current, another pass records nothing.
	require.NoError(t, f.s.RefreshNamespaceLabelsCarryForwardLevel(f.ctx, "root.team"))
	require.Empty(t, f.drain(t))
}
