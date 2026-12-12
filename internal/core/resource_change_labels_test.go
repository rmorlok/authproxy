package core

import (
	"errors"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encfield"
	scommon "github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

// relayUntilQuiet relays changes until a pass delivers nothing, so changes
// recorded by subscriber tasks are delivered too. It returns every change
// delivered, in order.
func (r *toolSetReconcileTest) relayUntilQuiet(t *testing.T) []ResourceChange {
	t.Helper()
	var all []ResourceChange
	for range 10 {
		delivered := r.relayChanges(t)
		if len(delivered) == 0 {
			return all
		}
		all = append(all, delivered...)
	}
	require.FailNow(t, "changes were still being delivered after 10 passes")
	return nil
}

// connectionLabel returns one of a stored connection's effective labels.
func (r *toolSetReconcileTest) connectionLabel(t *testing.T, id apid.ID, key string) string {
	t.Helper()
	connection, err := r.db.GetConnection(r.ctx, id)
	require.NoError(t, err)
	return connection.Labels[key]
}

// TestLabelChangeSubscribers covers namespace and connector relabels reaching
// the resources that inherit their labels through the outbox, with no direct
// propagation task.
func TestLabelChangeSubscribers(t *testing.T) {
	t.Run("a namespace relabel reaches nested namespaces level by level", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		connection := r.connection(t, "root.team_a.sub", "owner", database.ConnectionStateConfigured, map[string]string{})
		r.relayUntilQuiet(t)

		// Relabelling root.team_a delivers its change, then the child
		// namespace's, then the nested connection's.
		_, err := r.service.UpdateNamespaceLabels(r.ctx, "root.team_a", map[string]string{"tier": "pro"})
		require.NoError(t, err)
		delivered := r.relayUntilQuiet(t)
		require.Contains(t, delivered, ResourceChange{
			Kind: ResourceKindNamespace, Namespace: "root.team_a", Aspects: AspectLabels,
		})
		require.Contains(t, delivered, ResourceChange{
			Kind: ResourceKindNamespace, Namespace: "root.team_a.sub", Aspects: AspectLabels,
		})
		require.Contains(t, delivered, ResourceChange{
			Kind: ResourceKindConnection, ResourceId: connection.Id, Namespace: "root.team_a.sub", Aspects: AspectLabels,
		})

		// The nested connection now carries the label forward.
		require.Equal(t, "pro", r.connectionLabel(t, connection.Id, "apxy/ns/tier"))
	})

	t.Run("a connector relabel reaches its connections", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		connectorId := apid.New(apid.PrefixConnector)
		require.NoError(t, r.db.UpsertConnectorGeneration(r.ctx, &database.ConnectorWithDefinition{
			Id:                  connectorId,
			Generation:          1,
			Namespace:           "root.team_a",
			State:               database.ConnectorGenerationStateDraft,
			Labels:              map[string]string{"type": "calendar"},
			EncryptedDefinition: encfield.EncryptedField{ID: apid.MustParse("dek_test000000000001"), Data: "d"},
		}))
		connection := &database.Connection{
			Id:                  apid.New(apid.PrefixConnection),
			Namespace:           "root.team_a.sub",
			Name:                scommon.ResourceName("owner"),
			State:               database.ConnectionStateConfigured,
			ConnectorId:         connectorId,
			ConnectorGeneration: 1,
		}
		require.NoError(t, r.db.CreateConnection(r.ctx, connection))
		r.relayUntilQuiet(t)
		require.Equal(t, "calendar", r.connectionLabel(t, connection.Id, "apxy/cxr/type"))

		// Relabelling the connector delivers its change, and the connector label
		// subscriber refreshes the connection in the child namespace.
		_, err := r.db.UpdateConnectorLabels(r.ctx, connectorId, map[string]string{"type": "mail"})
		require.NoError(t, err)
		require.Contains(t, r.relayUntilQuiet(t), ResourceChange{
			Kind: ResourceKindConnector, ResourceId: connectorId, Namespace: "root.team_a", Aspects: AspectLabels,
		})
		require.Equal(t, "mail", r.connectionLabel(t, connection.Id, "apxy/cxr/type"))
	})

	t.Run("a relabel committed while Redis is down still propagates", func(t *testing.T) {
		r := newToolSetReconcileTest(t)
		connection := r.connection(t, "root.team_a", "owner", database.ConnectionStateConfigured, map[string]string{})
		r.relayUntilQuiet(t)

		// With Redis down, the relabel still commits, because it only writes the
		// database, and the relay can't hand its change to a subscriber.
		r.enqueueErr = errors.New("redis down")
		_, err := r.service.UpdateNamespaceLabels(r.ctx, "root.team_a", map[string]string{"tier": "pro"})
		require.NoError(t, err)
		// A short row lease lets the failed batch be claimed again right away.
		relay := r.service.newChangeRelay()
		relay.rowLease = time.Millisecond
		require.ErrorContains(t, relay.drain(r.ctx), "redis down")
		time.Sleep(10 * time.Millisecond)

		// The change stays pending in the outbox, and nothing has propagated.
		backlog, err := r.db.CountPendingResourceChanges(r.ctx)
		require.NoError(t, err)
		require.Equal(t, int64(1), backlog.Pending)
		require.Empty(t, r.connectionLabel(t, connection.Id, "apxy/ns/tier"))

		// Once Redis is back, the relay delivers the change and it propagates.
		r.enqueueErr = nil
		r.relayUntilQuiet(t)
		require.Equal(t, "pro", r.connectionLabel(t, connection.Id, "apxy/ns/tier"))
	})
}
