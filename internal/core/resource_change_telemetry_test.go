package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/aptelemetry"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/util"
)

// changeTelemetryFixture is an OTel SDK with an in-memory span recorder and a
// manual metric reader, so tests can inspect what the relay emits.
type changeTelemetryFixture struct {
	tel      *changeTelemetry
	tracer   trace.Tracer
	spans    *tracetest.SpanRecorder
	reader   *sdkmetric.ManualReader
	provider *aptelemetry.Providers
}

// newChangeTelemetryFixture builds the fixture and its changeTelemetry with
// every signal enabled.
func newChangeTelemetryFixture(t *testing.T) *changeTelemetryFixture {
	t.Helper()
	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		_ = mp.Shutdown(context.Background())
	})

	f := &changeTelemetryFixture{
		tracer: tp.Tracer("test"),
		spans:  spans,
		reader: reader,
		provider: &aptelemetry.Providers{
			Enabled:        true,
			TracerProvider: tp,
			MeterProvider:  mp,
			Propagator:     propagation.TraceContext{},
		},
	}
	tel, err := newChangeTelemetry(f.provider, &sconfig.Telemetry{Enabled: util.ToPtr(true)})
	require.NoError(t, err)
	f.tel = tel
	return f
}

// metric collects metrics and returns the one named name, or nil.
func (f *changeTelemetryFixture) metric(t *testing.T, name string) *metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, f.reader.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for i := range sm.Metrics {
			if sm.Metrics[i].Name == name {
				return &sm.Metrics[i]
			}
		}
	}
	return nil
}

// dispatchCounts returns the dispatch counter's totals keyed by
// subscriber/result.
func (f *changeTelemetryFixture) dispatchCounts(t *testing.T) map[string]int64 {
	t.Helper()
	counts := map[string]int64{}
	m := f.metric(t, metricResourceChangeDispatches)
	if m == nil {
		return counts
	}
	for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
		sub, _ := dp.Attributes.Value(attribute.Key(attrChangeSubscriber))
		result, _ := dp.Attributes.Value(attribute.Key(attrDispatchResult))
		counts[sub.AsString()+"/"+result.AsString()] = dp.Value
	}
	return counts
}

// spansNamed returns the ended spans with the given name.
func (f *changeTelemetryFixture) spansNamed(name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range f.spans.Ended() {
		if s.Name() == name {
			out = append(out, s)
		}
	}
	return out
}

// spanAttr returns the value of key on span, or an empty value.
func spanAttr(span sdktrace.ReadOnlySpan, key string) attribute.Value {
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key {
			return kv.Value
		}
	}
	return attribute.Value{}
}

func TestChangeRelayTracing(t *testing.T) {
	fx := newChangeTelemetryFixture(t)
	sub := &fakeSubscriber{name: "connections", kind: ResourceKindConnection}
	relay, queue, db := newRelayTest(t, sub)
	relay.registry.tel = fx.tel
	ctx := context.Background()

	// An idle drain opens no span.
	require.NoError(t, relay.drain(ctx))
	require.Empty(t, fx.spans.Ended())

	// A drain that finds changes opens one span with its totals.
	createConnectionChanges(t, db, apid.New(apid.PrefixConnection), apid.New(apid.PrefixConnection))
	require.NoError(t, relay.drain(ctx))
	drains := fx.spansNamed(spanRelayDrain)
	require.Len(t, drains, 1)
	drain := drains[0]
	require.Equal(t, int64(1), spanAttr(drain, attrDrainBatches).AsInt64())
	require.Equal(t, int64(2), spanAttr(drain, attrDrainClaimed).AsInt64())
	require.Equal(t, int64(2), spanAttr(drain, attrDrainMerged).AsInt64())
	require.Equal(t, int64(2), spanAttr(drain, attrDrainMarked).AsInt64())

	// Each subscriber task runs in a delivery span that continues the drain's
	// trace, linked to the span asynq opened for the task.
	mux := asynq.NewServeMux()
	relay.registry.registerTasks(mux)
	queued := queue.take()
	require.Len(t, queued, 2)
	taskCtx, taskSpan := fx.tracer.Start(ctx, "asynq.task")
	require.NoError(t, mux.ProcessTask(taskCtx, queued[0]))
	// The handler ended only its own span; asynq's is still open.
	require.True(t, taskSpan.IsRecording())
	taskSpan.End()
	deliveries := fx.spansNamed(spanChangeDeliver + " connections")
	require.Len(t, deliveries, 1)
	delivery := deliveries[0]
	require.Equal(t, drain.SpanContext().TraceID(), delivery.SpanContext().TraceID())
	require.Equal(t, drain.SpanContext().SpanID(), delivery.Parent().SpanID())
	require.Equal(t, trace.SpanKindConsumer, delivery.SpanKind())
	require.Len(t, delivery.Links(), 1)
	require.Equal(t, taskSpan.SpanContext().SpanID(), delivery.Links()[0].SpanContext.SpanID())
}

func TestChangeRelayTracingSkipsTasksWithoutTraceContext(t *testing.T) {
	fx := newChangeTelemetryFixture(t)
	sub := &fakeSubscriber{name: "connections", kind: ResourceKindConnection}
	relay, queue, _ := newRelayTest(t, sub)
	relay.registry.tel = fx.tel
	mux := asynq.NewServeMux()
	relay.registry.registerTasks(mux)

	// A dispatch outside any span carries no trace context.
	require.NoError(t, relay.registry.dispatch(context.Background(), testConnectionChange(), "1"))
	queued := queue.take()
	require.Len(t, queued, 1)

	// Its task runs in asynq's own span: no delivery span, and the task's
	// span isn't ended by the handler.
	taskCtx, taskSpan := fx.tracer.Start(context.Background(), "asynq.task")
	require.NoError(t, mux.ProcessTask(taskCtx, queued[0]))
	require.Empty(t, fx.spans.Ended())
	require.True(t, taskSpan.IsRecording())
	taskSpan.End()
	require.Len(t, sub.handled, 1)
}

func TestChangeRelayDispatchMetrics(t *testing.T) {
	fx := newChangeTelemetryFixture(t)
	first := &fakeSubscriber{name: "first", kind: ResourceKindConnection}
	second := &fakeSubscriber{name: "second", kind: ResourceKindConnection}
	relay, queue, _ := newRelayTest(t, first, second)
	relay.registry.tel = fx.tel
	ctx := context.Background()
	change := testConnectionChange()

	// The first dispatch queues a task for each subscriber.
	require.NoError(t, relay.registry.dispatch(ctx, change, "1"))
	require.Equal(t, map[string]int64{"first/queued": 1, "second/queued": 1}, fx.dispatchCounts(t))

	// Redispatching while the second subscriber's queue fails: the first is
	// deduplicated by task id and the second counts a failure.
	queue.fail["core:resource_change:second"] = errors.New("redis down")
	require.Error(t, relay.registry.dispatch(ctx, change, "1"))
	require.Equal(t, map[string]int64{
		"first/queued":       1,
		"first/deduplicated": 1,
		"second/queued":      1,
		"second/failed":      1,
	}, fx.dispatchCounts(t))
}

func TestChangeRelayBacklogGauges(t *testing.T) {
	fx := newChangeTelemetryFixture(t)
	relay, _, db := newRelayTest(t, &fakeSubscriber{name: "connections", kind: ResourceKindConnection})
	relay.registry.tel = fx.tel

	// Nothing is reported until the relay observes the backlog.
	require.Nil(t, fx.metric(t, metricResourceChangesPending))

	// While observed, the gauges report the pending rows and the oldest's age.
	stop, err := fx.tel.observeBacklog(db)
	require.NoError(t, err)
	createConnectionChanges(t, db, apid.New(apid.PrefixConnection), apid.New(apid.PrefixConnection))
	pending := fx.metric(t, metricResourceChangesPending)
	require.NotNil(t, pending)
	require.Equal(t, int64(2), pending.Data.(metricdata.Gauge[int64]).DataPoints[0].Value)
	age := fx.metric(t, metricResourceChangesOldestPendingAge)
	require.NotNil(t, age)
	require.GreaterOrEqual(t, age.Data.(metricdata.Gauge[float64]).DataPoints[0].Value, 0.0)

	// Nothing is published yet, so the event stream head is still 0.
	head := fx.metric(t, metricResourceEventsHead)
	require.NotNil(t, head)
	require.Equal(t, int64(0), head.Data.(metricdata.Gauge[int64]).DataPoints[0].Value)

	// Publishing the two changes advances the head to 2.
	claim, err := db.ClaimResourceChanges(context.Background(), 10, time.Minute)
	require.NoError(t, err)
	_, err = db.MarkResourceChangesPublished(context.Background(), claim)
	require.NoError(t, err)
	head = fx.metric(t, metricResourceEventsHead)
	require.Equal(t, int64(2), head.Data.(metricdata.Gauge[int64]).DataPoints[0].Value)

	// After the relay stops, this process stops reporting them.
	stop()
	require.Nil(t, fx.metric(t, metricResourceChangesPending))
}

func TestChangeTelemetryDisabled(t *testing.T) {
	// Without telemetry, there is nothing to build and the nil instrumentation
	// records nothing.
	tel, err := newChangeTelemetry(aptelemetry.NoopProviders(), &sconfig.Telemetry{})
	require.NoError(t, err)
	require.Nil(t, tel)
	require.Nil(t, tel.injectTraceContext(context.Background()))
	stop, err := tel.observeBacklog(nil)
	require.NoError(t, err)
	stop()
}
