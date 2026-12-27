package app_metrics

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/schema/common"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	rlschema "github.com/rmorlok/authproxy/internal/schema/resources/rate_limit"
	"github.com/rmorlok/authproxy/internal/test_utils"
	"github.com/stretchr/testify/require"
	clock "k8s.io/utils/clock/testing"
)

// TestResourceSnapshotTask_CreatesSamplesAndIsIdempotent checks that re-running a
// snapshot preserves one sample for each resource and each connector generation.
func TestResourceSnapshotTask_CreatesSamplesAndIsIdempotent(t *testing.T) {
	ctx, mainDB, _, store, retriever, handler := newResourceSnapshotTestHarness(t)
	now := time.Date(2026, time.May, 29, 12, 7, 0, 0, time.UTC)
	sampledAt := time.Date(2026, time.May, 29, 12, 0, 0, 0, time.UTC)
	ctx = apctx.NewBuilder(ctx).WithClock(clock.NewFakeClock(now)).Build()

	actorID := apid.New(apid.PrefixActor)
	require.NoError(t, mainDB.CreateActor(ctx, &database.Actor{
		Id:         actorID,
		Namespace:  "root.metrics",
		ExternalId: "user-123",
		Labels:     database.Labels{"team": "platform"},
	}))

	connID := apid.New(apid.PrefixConnection)
	connectorID := apid.New(apid.PrefixConnector)
	require.NoError(t, mainDB.CreateConnection(ctx, &database.Connection{
		Id:                  connID,
		Namespace:           "root.metrics",
		ConnectorId:         connectorID,
		ConnectorGeneration: 2,
		State:               database.ConnectionStateConfigured,
		HealthState:         database.ConnectionHealthStateUnhealthy,
		Labels:              database.Labels{"connector": "crm"},
	}))

	// A draft alongside a primary leaves the connector active.
	connectorResourceID := apid.New(apid.PrefixConnector)
	insertConnectorGeneration(t, ctx, mainDB, connectorResourceID, 1, database.ConnectorGenerationStatePrimary)
	insertConnectorGeneration(t, ctx, mainDB, connectorResourceID, 2, database.ConnectorGenerationStateDraft)

	rateLimitID := apid.New(apid.PrefixRateLimit)
	require.NoError(t, mainDB.CreateRateLimit(ctx, &database.RateLimit{
		Id:         rateLimitID,
		Namespace:  "root.metrics",
		Definition: validSnapshotRateLimitDef(),
		Labels:     database.Labels{"scope": "proxy"},
	}))

	// Run both entry points in the same interval to exercise sample replacement.
	require.NoError(t, handler.runResourceSnapshotTask(ctx, asynq.NewTask(taskTypeResourceSnapshot, nil)))
	require.NoError(t, handler.SnapshotResources(ctx, now))

	connectionSamples := listConnectionSamples(t, retriever, ctx, sampledAt)
	require.Len(t, connectionSamples, 1)
	require.Equal(t, connID, connectionSamples[0].ResourceID)
	require.Equal(t, sampledAt, connectionSamples[0].SampledAt)
	require.Equal(t, "root.metrics", connectionSamples[0].Namespace)
	require.Equal(t, database.ConnectionStateConfigured, connectionSamples[0].State)
	require.Equal(t, database.ConnectionHealthStateUnhealthy, connectionSamples[0].HealthState)
	require.Equal(t, connectorID, connectionSamples[0].ConnectorID)
	require.Equal(t, uint64(2), connectionSamples[0].ConnectorGeneration)
	require.Equal(t, "crm", connectionSamples[0].Labels["connector"])

	actorSamples := listActorSamples(t, retriever, ctx, sampledAt)
	require.Len(t, actorSamples, 1)
	require.Equal(t, actorID, actorSamples[0].ResourceID)
	require.Equal(t, sampledAt, actorSamples[0].SampledAt)
	require.Equal(t, "root.metrics", actorSamples[0].Namespace)
	require.Equal(t, "user-123", actorSamples[0].ExternalID)
	require.Equal(t, "platform", actorSamples[0].Labels["team"])

	// One connector sample records the lifecycle and points to the primary.
	connectorSamples := listConnectorSamples(t, retriever, ctx, sampledAt)
	require.Len(t, connectorSamples, 1)
	require.Equal(t, connectorResourceID, connectorSamples[0].ResourceID)
	require.Equal(t, sampledAt, connectorSamples[0].SampledAt)
	require.Equal(t, "root.metrics", connectorSamples[0].Namespace)
	require.Equal(t, database.ConnectorStateActive, connectorSamples[0].State)
	require.Equal(t, uint64(1), connectorSamples[0].ConnectorGeneration)

	// Both generations keep their own release state, regardless of retrieval order.
	connectorGenerationSamples := listConnectorGenerationSamples(t, retriever, ctx, sampledAt)
	require.Len(t, connectorGenerationSamples, 2)
	releases := make(map[uint64]database.ConnectorGenerationState)
	for _, sample := range connectorGenerationSamples {
		require.Equal(t, connectorResourceID, sample.ResourceID)
		releases[sample.ConnectorGeneration] = sample.State
	}
	require.Equal(t, database.ConnectorGenerationStatePrimary, releases[1])
	require.Equal(t, database.ConnectorGenerationStateDraft, releases[2])

	namespaceSamples := listNamespaceSamples(t, retriever, ctx, sampledAt)
	require.Contains(t, namespaceSampleIDs(namespaceSamples), "root.metrics")

	rateLimitSamples := listRateLimitSamples(t, retriever, ctx, sampledAt)
	require.Len(t, rateLimitSamples, 1)
	require.Equal(t, rateLimitID, rateLimitSamples[0].ResourceID)
	require.Equal(t, "root.metrics", rateLimitSamples[0].Namespace)
	require.Equal(t, string(rlschema.ModeObserve), rateLimitSamples[0].Mode)
	require.Equal(t, "proxy", rateLimitSamples[0].Labels["scope"])

	require.NoError(t, store.StoreActorResourceSamples(ctx, nil), "empty stores remain no-ops")
}

func TestResourceSnapshotTask_DeletedResourcesDoNotAppearInLaterSlices(t *testing.T) {
	ctx, mainDB, _, _, retriever, handler := newResourceSnapshotTestHarness(t)
	firstClock := clock.NewFakeClock(time.Date(2026, time.May, 29, 12, 7, 0, 0, time.UTC))
	ctx = apctx.NewBuilder(ctx).WithClock(firstClock).Build()
	firstSampledAt := time.Date(2026, time.May, 29, 12, 0, 0, 0, time.UTC)
	secondSampledAt := time.Date(2026, time.May, 29, 12, 15, 0, 0, time.UTC)

	actorID := apid.New(apid.PrefixActor)
	require.NoError(t, mainDB.CreateActor(ctx, &database.Actor{
		Id:         actorID,
		Namespace:  "root.metrics",
		ExternalId: "deleted-user",
	}))

	connID := apid.New(apid.PrefixConnection)
	require.NoError(t, mainDB.CreateConnection(ctx, &database.Connection{
		Id:                  connID,
		Namespace:           "root.metrics",
		ConnectorId:         apid.New(apid.PrefixConnector),
		ConnectorGeneration: 1,
		State:               database.ConnectionStateConfigured,
	}))

	connectorResourceID := apid.New(apid.PrefixConnector)
	insertConnectorGeneration(t, ctx, mainDB, connectorResourceID, 1, database.ConnectorGenerationStatePrimary)

	require.NoError(t, mainDB.EnsureNamespaceByPath(ctx, "root.metrics.deleted"))

	rateLimitID := apid.New(apid.PrefixRateLimit)
	require.NoError(t, mainDB.CreateRateLimit(ctx, &database.RateLimit{
		Id:         rateLimitID,
		Namespace:  "root.metrics",
		Definition: validSnapshotRateLimitDef(),
	}))

	require.NoError(t, handler.SnapshotResources(ctx, firstClock.Now()))

	firstClock.SetTime(time.Date(2026, time.May, 29, 12, 16, 0, 0, time.UTC))
	require.NoError(t, mainDB.DeleteActor(ctx, actorID))
	require.NoError(t, mainDB.DeleteConnection(ctx, connID))
	require.NoError(t, mainDB.DeleteConnector(ctx, connectorResourceID))
	require.NoError(t, mainDB.DeleteNamespace(ctx, "root.metrics.deleted"))
	require.NoError(t, mainDB.DeleteRateLimit(ctx, rateLimitID))
	require.NoError(t, handler.SnapshotResources(ctx, firstClock.Now()))

	firstConnectionSamples := listConnectionSamples(t, retriever, ctx, firstSampledAt)
	require.Len(t, firstConnectionSamples, 1)
	secondConnectionSamples := listConnectionSamples(t, retriever, ctx, secondSampledAt)
	require.Empty(t, secondConnectionSamples)

	firstActorSamples := listActorSamples(t, retriever, ctx, firstSampledAt)
	require.Len(t, firstActorSamples, 1)
	secondActorSamples := listActorSamples(t, retriever, ctx, secondSampledAt)
	require.Empty(t, secondActorSamples)

	firstConnectorSamples := listConnectorSamples(t, retriever, ctx, firstSampledAt)
	require.Len(t, firstConnectorSamples, 1)
	secondConnectorSamples := listConnectorSamples(t, retriever, ctx, secondSampledAt)
	require.Empty(t, secondConnectorSamples)

	firstConnectorGenerationSamples := listConnectorGenerationSamples(t, retriever, ctx, firstSampledAt)
	require.Len(t, firstConnectorGenerationSamples, 1)
	secondConnectorGenerationSamples := listConnectorGenerationSamples(t, retriever, ctx, secondSampledAt)
	require.Empty(t, secondConnectorGenerationSamples)

	firstNamespaceSamples := listNamespaceSamples(t, retriever, ctx, firstSampledAt)
	require.Contains(t, namespaceSampleIDs(firstNamespaceSamples), "root.metrics.deleted")
	secondNamespaceSamples := listNamespaceSamples(t, retriever, ctx, secondSampledAt)
	require.NotContains(t, namespaceSampleIDs(secondNamespaceSamples), "root.metrics.deleted")

	firstRateLimitSamples := listRateLimitSamples(t, retriever, ctx, firstSampledAt)
	require.Len(t, firstRateLimitSamples, 1)
	secondRateLimitSamples := listRateLimitSamples(t, retriever, ctx, secondSampledAt)
	require.Empty(t, secondRateLimitSamples)
}

// pageRecordingStore records the IDs of each page of connection, connector and
// connector generation samples the snapshot stores, before passing it on, so a test
// can see how the snapshot paged through the database.
type pageRecordingStore struct {
	ResourceSampleStore
	connectionPages          [][]apid.ID
	connectorPages           [][]apid.ID
	connectorGenerationPages [][]apid.ID
}

func (s *pageRecordingStore) StoreConnectionResourceSamples(ctx context.Context, samples []*ConnectionResourceSample) error {
	ids := make([]apid.ID, 0, len(samples))
	for _, sample := range samples {
		ids = append(ids, sample.ResourceID)
	}
	s.connectionPages = append(s.connectionPages, ids)
	return s.ResourceSampleStore.StoreConnectionResourceSamples(ctx, samples)
}

func (s *pageRecordingStore) StoreConnectorResourceSamples(ctx context.Context, samples []*ConnectorResourceSample) error {
	ids := make([]apid.ID, 0, len(samples))
	for _, sample := range samples {
		ids = append(ids, sample.ResourceID)
	}
	s.connectorPages = append(s.connectorPages, ids)
	return s.ResourceSampleStore.StoreConnectorResourceSamples(ctx, samples)
}

func (s *pageRecordingStore) StoreConnectorGenerationResourceSamples(ctx context.Context, samples []*ConnectorGenerationResourceSample) error {
	ids := make([]apid.ID, 0, len(samples))
	for _, sample := range samples {
		ids = append(ids, sample.ResourceID)
	}
	s.connectorGenerationPages = append(s.connectorGenerationPages, ids)
	return s.ResourceSampleStore.StoreConnectorGenerationResourceSamples(ctx, samples)
}

// requireKeyOrderedPages asserts that pages, joined, are exactly the IDs of table in
// the database's own ID order, in pages of at most pageSize. That is the shape of a
// walk by key, where each page continues after the last ID of the one before; an offset
// walk in creation order would not follow ID order. The order is read from the
// database because PostgreSQL compares text by collation, not Go byte order.
func requireKeyOrderedPages(t *testing.T, rawDB *sql.DB, table string, pages [][]apid.ID, pageSize int) {
	t.Helper()
	rows, err := rawDB.Query(fmt.Sprintf("SELECT id FROM %s WHERE deleted_at IS NULL ORDER BY id ASC", table))
	require.NoError(t, err)
	defer rows.Close()
	var want []apid.ID
	for rows.Next() {
		var id apid.ID
		require.NoError(t, rows.Scan(&id))
		want = append(want, id)
	}
	require.NoError(t, rows.Err())

	var got []apid.ID
	for _, page := range pages {
		require.LessOrEqual(t, len(page), pageSize)
		got = append(got, page...)
	}
	require.Equal(t, want, got)
}

// TestResourceSnapshotTask_ReadsEachRowOnceByKey covers #1037: the snapshot walks each
// listing by key, so every row is read once rather than re-scanned under an offset.
func TestResourceSnapshotTask_ReadsEachRowOnceByKey(t *testing.T) {
	const (
		pageSize = 10
		rowCount = 25
	)
	ctx, mainDB, rawDB, store, _, handler := newResourceSnapshotTestHarness(t)
	recorder := &pageRecordingStore{ResourceSampleStore: store}
	handler.store = recorder
	handler.batchSize = pageSize

	// Rows are created with descending timestamps, so creation order (the old
	// offset walk's order for connections) disagrees with ID order.
	base := time.Date(2026, time.May, 29, 12, 0, 0, 0, time.UTC)
	connectors := make(map[apid.ID]bool, rowCount)
	for i := 0; i < rowCount; i++ {
		createdCtx := apctx.NewBuilder(ctx).WithClock(clock.NewFakeClock(base.Add(-time.Duration(i) * time.Minute))).Build()
		connID := apid.New(apid.PrefixConnection)
		require.NoError(t, mainDB.CreateConnection(createdCtx, &database.Connection{
			Id:                  connID,
			Namespace:           "root.metrics",
			ConnectorId:         apid.New(apid.PrefixConnector),
			ConnectorGeneration: 1,
			State:               database.ConnectionStateConfigured,
		}))

		// Each connector has one generation, so it yields one connector sample and one
		// generation sample.
		connectorID := apid.New(apid.PrefixConnector)
		insertConnectorGeneration(t, createdCtx, mainDB, connectorID, 1, database.ConnectorGenerationStatePrimary)
		connectors[connectorID] = true
	}

	// One snapshot spans three pages of each listing.
	require.NoError(t, handler.SnapshotResources(ctx, base))

	// Connections and connectors are read by ID, each once.
	requireKeyOrderedPages(t, rawDB, database.ConnectionsTable, recorder.connectionPages, pageSize)
	requireKeyOrderedPages(t, rawDB, database.ConnectorsTable, recorder.connectorPages, pageSize)

	// Generation samples are identified by connector, and the walk follows generation
	// row IDs, so only check that each generation is read once in full pages.
	seen := make(map[apid.ID]int)
	for _, page := range recorder.connectorGenerationPages {
		require.LessOrEqual(t, len(page), pageSize)
		for _, id := range page {
			seen[id]++
		}
	}
	require.Len(t, seen, rowCount)
	for id := range connectors {
		require.Equal(t, 1, seen[id], id)
	}
}

func TestResourceSnapshotTask_CronUsesConfiguredInterval(t *testing.T) {
	handler := NewResourceSnapshotTaskHandler(
		nil,
		nil,
		&sconfig.AppMetrics{Database: &sconfig.Database{InnerVal: &sconfig.DatabaseSqlite{Path: "unused.db"}}},
		test_utils.NewTestLogger(),
	)

	tasks := handler.GetCronTasks()
	require.Len(t, tasks, 1)
	require.Equal(t, "@every 15m0s", tasks[0].Cronspec)
	require.Equal(t, taskTypeResourceSnapshot, tasks[0].Task.Type())

	handler.cfg.ResourceSnapshotInterval = &sconfig.HumanDuration{Duration: 5 * time.Minute}
	tasks = handler.GetCronTasks()
	require.Len(t, tasks, 1)
	require.Equal(t, "@every 5m0s", tasks[0].Cronspec)
}

func newResourceSnapshotTestHarness(t testing.TB) (
	context.Context,
	database.DB,
	*sql.DB,
	ResourceSampleStore,
	ResourceSampleRetriever,
	*ResourceSnapshotTaskHandler,
) {
	t.Helper()

	_, mainDB, rawDB := database.MustApplyBlankTestDbConfigRaw(t, nil)
	require.NoError(t, mainDB.EnsureNamespaceByPath(context.Background(), "root.metrics"))
	store, retriever, _ := MustNewBlankRequestEventsStore(t)
	resourceStore := store.(ResourceSampleStore)
	resourceRetriever := retriever.(ResourceSampleRetriever)
	handler := NewResourceSnapshotTaskHandler(
		mainDB,
		resourceStore,
		&sconfig.AppMetrics{
			Database:                 &sconfig.Database{InnerVal: &sconfig.DatabaseSqlite{Path: "unused.db"}},
			ResourceSnapshotInterval: &sconfig.HumanDuration{Duration: 15 * time.Minute},
		},
		test_utils.NewTestLogger(),
	)

	return context.Background(), mainDB, rawDB, resourceStore, resourceRetriever, handler
}

// insertConnectorGeneration uses the normal write path so snapshot fixtures
// derive their lifecycle from all generations just as production connectors do.
func insertConnectorGeneration(
	t testing.TB,
	ctx context.Context,
	db database.DB,
	id apid.ID,
	generation uint64,
	state database.ConnectorGenerationState,
) {
	t.Helper()
	require.NoError(t, db.UpsertConnectorGeneration(ctx, &database.ConnectorWithDefinition{
		Id:              id,
		Namespace:       "root.metrics",
		Generation:      generation,
		GenerationState: state,
		Labels:          database.Labels{"type": "test"},
		EncryptedDefinition: encfield.EncryptedField{
			ID:   apid.New(apid.PrefixDataEncryptionKey),
			Data: "encrypted-def",
		},
	}))
}

func validSnapshotRateLimitDef() rlschema.RateLimitSpec {
	return rlschema.RateLimitSpec{
		Mode: rlschema.ModeObserve,
		Selector: rlschema.Selector{
			Methods:      []string{"GET"},
			RequestTypes: []common.RequestType{common.RequestTypeProxy},
		},
		Bucket: rlschema.Bucket{Dimensions: []string{rlschema.DimensionActor}},
		Algorithm: rlschema.Algorithm{
			TokenBucket: &rlschema.TokenBucket{Capacity: 60, RefillRate: 1},
		},
	}
}

func listConnectionSamples(
	t testing.TB,
	retriever ResourceSampleRetriever,
	ctx context.Context,
	sampledAt time.Time,
) []*ConnectionResourceSample {
	t.Helper()
	samples, err := retriever.ListConnectionResourceSamples(ctx, ResourceSampleQuery{
		Start: &sampledAt,
		End:   &sampledAt,
	})
	require.NoError(t, err)
	return samples
}

func listActorSamples(
	t testing.TB,
	retriever ResourceSampleRetriever,
	ctx context.Context,
	sampledAt time.Time,
) []*ActorResourceSample {
	t.Helper()
	samples, err := retriever.ListActorResourceSamples(ctx, ResourceSampleQuery{
		Start: &sampledAt,
		End:   &sampledAt,
	})
	require.NoError(t, err)
	return samples
}

func listConnectorSamples(
	t testing.TB,
	retriever ResourceSampleRetriever,
	ctx context.Context,
	sampledAt time.Time,
) []*ConnectorResourceSample {
	t.Helper()
	samples, err := retriever.ListConnectorResourceSamples(ctx, ResourceSampleQuery{
		Start: &sampledAt,
		End:   &sampledAt,
	})
	require.NoError(t, err)
	return samples
}

func listConnectorGenerationSamples(
	t testing.TB,
	retriever ResourceSampleRetriever,
	ctx context.Context,
	sampledAt time.Time,
) []*ConnectorGenerationResourceSample {
	t.Helper()
	samples, err := retriever.ListConnectorGenerationResourceSamples(ctx, ResourceSampleQuery{
		Start: &sampledAt,
		End:   &sampledAt,
	})
	require.NoError(t, err)
	return samples
}

func listNamespaceSamples(
	t testing.TB,
	retriever ResourceSampleRetriever,
	ctx context.Context,
	sampledAt time.Time,
) []*NamespaceResourceSample {
	t.Helper()
	samples, err := retriever.ListNamespaceResourceSamples(ctx, ResourceSampleQuery{
		Start: &sampledAt,
		End:   &sampledAt,
	})
	require.NoError(t, err)
	return samples
}

func namespaceSampleIDs(samples []*NamespaceResourceSample) []string {
	ids := make([]string, 0, len(samples))
	for _, sample := range samples {
		ids = append(ids, sample.ResourceID)
	}
	return ids
}

func listRateLimitSamples(
	t testing.TB,
	retriever ResourceSampleRetriever,
	ctx context.Context,
	sampledAt time.Time,
) []*RateLimitResourceSample {
	t.Helper()
	samples, err := retriever.ListRateLimitResourceSamples(ctx, ResourceSampleQuery{
		Start: &sampledAt,
		End:   &sampledAt,
	})
	require.NoError(t, err)
	return samples
}
