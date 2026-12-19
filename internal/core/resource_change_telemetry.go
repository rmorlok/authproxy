package core

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/aptelemetry"
	"github.com/rmorlok/authproxy/internal/database"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
)

const (
	// changeTelemetryInstrumentationName is the instrumentation scope of the
	// relay's spans and metrics.
	changeTelemetryInstrumentationName = "github.com/rmorlok/authproxy/internal/core/resource_changes"

	// metricResourceChangesPending is the number of outbox rows not yet
	// published.
	metricResourceChangesPending = "authproxy.resource_changes.pending"

	// metricResourceChangesOldestPendingAge is how long the oldest unpublished
	// row has waited, in seconds.
	metricResourceChangesOldestPendingAge = "authproxy.resource_changes.oldest_pending_age"

	// metricResourceChangeDispatches counts the relay's attempts to queue a
	// merged change for a subscriber, by result.
	metricResourceChangeDispatches = "authproxy.resource_changes.dispatches"

	// metricResourceEventsHead is the newest sequence in the resource event
	// stream. Its rate is how fast events are published, and readers compare
	// their position with it to see how far behind they are.
	metricResourceEventsHead = "authproxy.resource_events.head"

	// spanRelayDrain is the span covering one relay drain that found changes.
	spanRelayDrain = "resource_changes.relay.drain"

	// spanChangeDeliver is the span a subscriber task opens as a child of the
	// drain that dispatched it.
	spanChangeDeliver = "resource_changes.deliver"

	attrChangeSubscriber = "authproxy.resource_change.subscriber"
	attrChangeKind       = "authproxy.resource_change.kind"
	attrDispatchResult   = "authproxy.resource_change.dispatch_result"
	attrDrainBatches     = "authproxy.resource_change.relay.batches"
	attrDrainClaimed     = "authproxy.resource_change.relay.claimed"
	attrDrainMerged      = "authproxy.resource_change.relay.merged"
	attrDrainMarked      = "authproxy.resource_change.relay.marked"
)

// dispatchResult is the bounded set of outcomes recorded on the dispatch
// counter.
type dispatchResult string

const (
	// dispatchQueued means a new task was queued for the subscriber.
	dispatchQueued dispatchResult = "queued"

	// dispatchDeduplicated means asynq already held a task with the same id,
	// from an earlier dispatch of the same change, so nothing new was queued.
	dispatchDeduplicated dispatchResult = "deduplicated"

	// dispatchFailed means queueing failed; the batch stays unmarked and is
	// claimed again after its row lease.
	dispatchFailed dispatchResult = "failed"
)

// changeTelemetry is the resource change relay's instrumentation: the backlog
// gauges, the per-subscriber dispatch counter, the drain span, and the trace
// context carried from a drain into the subscriber tasks it queues.
//
// A nil *changeTelemetry is valid and records nothing; tests and services
// built without telemetry use it. When the traces or metrics signal is off,
// the matching instruments are no-ops.
type changeTelemetry struct {
	// tracer opens drain and delivery spans. It is a no-op tracer when traces
	// are off.
	tracer trace.Tracer

	// propagator writes the drain's trace context into task payloads and reads
	// it back in the subscriber task.
	propagator propagation.TextMapPropagator

	// meter registers the backlog gauges' callback; nil when metrics are off.
	meter metric.Meter

	// pending and oldestAge are the backlog gauges, observed only by the
	// process running the relay. Nil when metrics are off.
	pending   metric.Int64ObservableGauge
	oldestAge metric.Float64ObservableGauge

	// eventHead is the resource event stream's newest sequence, observed with
	// the backlog gauges. Nil when metrics are off.
	eventHead metric.Int64ObservableGauge

	// dispatches counts dispatch outcomes per subscriber, kind and result. Nil
	// when metrics are off.
	dispatches metric.Int64Counter
}

// newChangeTelemetry builds the relay's instrumentation from providers and
// cfg. It returns nil, which records nothing, when telemetry isn't
// configured, and an error only if an instrument can't be created.
func newChangeTelemetry(providers *aptelemetry.Providers, cfg *sconfig.Telemetry) (*changeTelemetry, error) {
	if providers == nil || !providers.Enabled {
		return nil, nil
	}

	t := &changeTelemetry{
		tracer:     providers.TracerProvider.Tracer(changeTelemetryInstrumentationName),
		propagator: providers.Propagator,
	}
	if !cfg.TracesEnabled() {
		// A no-op tracer still carries an extracted remote span context, so
		// a delivery joins the drain's trace if another process records it.
		t.tracer = tracenoop.NewTracerProvider().Tracer(changeTelemetryInstrumentationName)
	}
	if !cfg.MetricsEnabled() || providers.MeterProvider == nil {
		return t, nil
	}

	t.meter = providers.MeterProvider.Meter(changeTelemetryInstrumentationName)

	var err error
	t.pending, err = t.meter.Int64ObservableGauge(
		metricResourceChangesPending,
		metric.WithUnit("{change}"),
		metric.WithDescription("Resource change outbox rows not yet published to subscribers. Reported by the worker running the relay."),
	)
	if err != nil {
		return nil, fmt.Errorf("resource changes: create pending gauge: %w", err)
	}

	t.oldestAge, err = t.meter.Float64ObservableGauge(
		metricResourceChangesOldestPendingAge,
		metric.WithUnit("s"),
		metric.WithDescription("Age of the oldest unpublished resource change, or 0 when none are pending. Reported by the worker running the relay."),
	)
	if err != nil {
		return nil, fmt.Errorf("resource changes: create oldest pending age gauge: %w", err)
	}

	t.eventHead, err = t.meter.Int64ObservableGauge(
		metricResourceEventsHead,
		metric.WithUnit("{event}"),
		metric.WithDescription("Newest sequence in the resource event stream. Reported by the worker running the relay."),
	)
	if err != nil {
		return nil, fmt.Errorf("resource changes: create event head gauge: %w", err)
	}

	t.dispatches, err = t.meter.Int64Counter(
		metricResourceChangeDispatches,
		metric.WithUnit("{task}"),
		metric.WithDescription("Merged resource changes the relay dispatched to a subscriber, by result: queued, deduplicated or failed."),
	)
	if err != nil {
		return nil, fmt.Errorf("resource changes: create dispatches counter: %w", err)
	}

	return t, nil
}

// observeBacklog registers a callback that reports db's outbox backlog and
// event stream head on each metric collection, and returns a function that unregisters it. The
// relay calls it while it runs, so only the lock holder queries the backlog
// and the gauges aren't reported once per worker. A failed count is skipped
// for that collection rather than failing the metric pipeline, and so is a
// failed head read, independently.
func (t *changeTelemetry) observeBacklog(db database.DB) (stop func(), err error) {
	if t == nil || t.meter == nil {
		return func() {}, nil
	}

	reg, err := t.meter.RegisterCallback(
		func(ctx context.Context, observer metric.Observer) error {
			if bounds, err := db.GetResourceEventBounds(ctx); err == nil {
				observer.ObserveInt64(t.eventHead, bounds.Head)
			}

			backlog, err := db.CountPendingResourceChanges(ctx)
			if err != nil {
				return nil
			}

			age := 0.0
			if backlog.OldestCreatedAt != nil {
				age = max(apctx.GetClock(ctx).Now().Sub(*backlog.OldestCreatedAt).Seconds(), 0)
			}
			observer.ObserveInt64(t.pending, backlog.Pending)
			observer.ObserveFloat64(t.oldestAge, age)
			return nil
		},
		t.pending,
		t.oldestAge,
		t.eventHead,
	)
	if err != nil {
		return nil, fmt.Errorf("resource changes: register backlog callback: %w", err)
	}
	return func() { _ = reg.Unregister() }, nil
}

// recordDispatch counts one dispatch of a change of kind to subscriber.
func (t *changeTelemetry) recordDispatch(
	ctx context.Context,
	subscriber string,
	kind ResourceKind,
	result dispatchResult,
) {
	if t == nil || t.dispatches == nil {
		return
	}
	t.dispatches.Add(ctx, 1, metric.WithAttributes(
		attribute.String(attrChangeSubscriber, subscriber),
		attribute.String(attrChangeKind, string(kind)),
		attribute.String(attrDispatchResult, string(result)),
	))
}

// startDrain opens the span for a drain that found changes. The returned
// context carries the span, so the drain's queries and the trace context
// written into dispatched tasks belong to it. With a nil receiver it returns
// ctx unchanged and a non-recording span.
func (t *changeTelemetry) startDrain(ctx context.Context) (context.Context, trace.Span) {
	if t == nil {
		return ctx, nonRecordingSpan()
	}
	return t.tracer.Start(ctx, spanRelayDrain, trace.WithSpanKind(trace.SpanKindInternal))
}

// nonRecordingSpan returns a span that records nothing and isn't the caller's
// current span, so ending it is harmless. The no-op paths return it rather
// than the context's span, which belongs to the caller and must not be ended.
func nonRecordingSpan() trace.Span {
	return trace.SpanFromContext(context.Background())
}

// endDrain records a drain's totals and error on span and ends it.
func endDrain(span trace.Span, stats drainStats, err error) {
	span.SetAttributes(
		attribute.Int(attrDrainBatches, stats.batches),
		attribute.Int(attrDrainClaimed, stats.claimed),
		attribute.Int(attrDrainMerged, stats.merged),
		attribute.Int64(attrDrainMarked, stats.marked),
	)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// injectTraceContext returns ctx's trace context as a carrier for a task
// payload, or nil when there is nothing to carry.
func (t *changeTelemetry) injectTraceContext(ctx context.Context) map[string]string {
	if t == nil || t.propagator == nil {
		return nil
	}
	carrier := propagation.MapCarrier{}
	t.propagator.Inject(ctx, carrier)
	if len(carrier) == 0 {
		return nil
	}
	return carrier
}

// startDelivery opens a subscriber task's delivery span as a child of the
// drain whose trace context the task carries, linked to the task's own span
// so the asynq processing span stays reachable. Without a carried trace
// context, or with a nil receiver, it returns ctx and a non-recording span,
// leaving the task in the trace asynq started; ending that span is harmless.
func (t *changeTelemetry) startDelivery(
	ctx context.Context,
	carrier map[string]string,
	subscriber string,
	kind ResourceKind,
) (context.Context, trace.Span) {
	if t == nil || t.propagator == nil || len(carrier) == 0 {
		return ctx, nonRecordingSpan()
	}

	taskSpan := trace.SpanContextFromContext(ctx)
	parent := t.propagator.Extract(ctx, propagation.MapCarrier(carrier))
	if !trace.SpanContextFromContext(parent).IsValid() {
		return ctx, nonRecordingSpan()
	}

	opts := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String(attrChangeSubscriber, subscriber),
			attribute.String(attrChangeKind, string(kind)),
		),
	}
	if taskSpan.IsValid() {
		opts = append(opts, trace.WithLinks(trace.Link{SpanContext: taskSpan}))
	}
	return t.tracer.Start(parent, spanChangeDeliver+" "+subscriber, opts...)
}
