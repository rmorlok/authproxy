package routes

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/apredis"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	schemaapiopenapi "github.com/rmorlok/authproxy/internal/schema/api/openapi"
	actorschema "github.com/rmorlok/authproxy/internal/schema/resources/actor"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
)

var (
	_ = schemaapiopenapi.ListResourceEventsResponseJson{}
	_ = schemaapiopenapi.ResourceEventsGoneResponseJson{}
)

const (
	resourceEventDefaultLimit = 100
	resourceEventMaxLimit     = 500

	// resourceEventWindow is the most sequences one request scans. Sequences
	// have no gaps, so it bounds the rows read however few of them match.
	resourceEventWindow = 10_000

	// resourceEventFromLatest is the from value that skips everything already
	// published.
	resourceEventFromLatest = "latest"

	// resourceEventBeforeLatest is the before value that starts a newest-first
	// read at the newest event.
	resourceEventBeforeLatest = "latest"
)

// ListResourceEventsRequestQueryParams are the parameters of
// GET /resource-events. Continue carries the position and filters of an
// earlier response, so only Limit and Wait can be combined with it.
type ListResourceEventsRequestQueryParams struct {
	Continue    *string  `form:"continue"`
	After       *string  `form:"after"`
	From        *string  `form:"from"`
	Before      *string  `form:"before"`
	Kinds       []string `form:"kind"`
	Changes     []string `form:"changes"`
	Namespace   *string  `form:"namespace"`
	ResourceIds []string `form:"resourceId"`
	ActorIds    []string `form:"actorId"`
	Limit       *int     `form:"limit"`
	Wait        *string  `form:"wait"`
}

// resourceEventReader is the part of the database the event stream needs.
type resourceEventReader interface {
	ListResourceEvents(ctx context.Context, q database.ResourceEventQuery) ([]database.ResourceEvent, error)
	GetResourceEventBounds(ctx context.Context) (*database.ResourceEventBounds, error)
	FirstResourceEventSince(ctx context.Context, since time.Time) (sequence int64, found bool, err error)
}

// ResourceEventsRoutes serves the stream of published resource changes to host
// applications. The server keeps no state for its readers: each response
// returns the position to resume from.
type ResourceEventsRoutes struct {
	authService auth.A
	db          resourceEventReader
	logger      *slog.Logger

	// notifier wakes waiting requests when events are published.
	notifier *resourceEventNotifier

	// window and pollInterval are resourceEventWindow and
	// resourceEventPollInterval except in tests.
	window       int64
	pollInterval time.Duration
}

// @Summary		List resource events
// @Description	Read published resource changes in order. Save metadata.continue and pass it back as continue to resume after this page. A page can be short or empty while metadata.caughtUp is false; keep reading until it is true, then pass wait to be answered as soon as there is more. With before, events are returned newest first instead, to show history, and caughtUp means the oldest retained event was reached.
// @Tags			resource-events
// @Produce		json
// @Param			continue	query		string		false	"metadata.continue from an earlier response. Carries its position and filters, so only limit and wait can be combined with it"
// @Param			after		query		string		false	"Start after this sequence. 0, the default, starts at the oldest retained event"
// @Param			from		query		string		false	"Start at 'latest', for only events published from now on, or at an RFC 3339 time: the lowest retained sequence published at or after it, or the current head if there is none. The time only sets the starting position. Events then follow sequence order, so later ones can have earlier publication times, and a future time does not delay delivery. Cannot be combined with after"
// @Param			before		query		string		false	"Read newest first, starting below this sequence, or at the newest event with 'latest'. Cannot be combined with after, from or wait"
// @Param			kind		query		[]string	false	"Resource kinds to include, such as Connection"	collectionFormat(multi)
// @Param			changes		query		[]string	false	"Include events with at least one of these changes: created, state, labels, spec, deleted, annotations, membership"	collectionFormat(multi)
// @Param			namespace	query		string		false	"Namespace matcher"
// @Param			resourceId	query		[]string	false	"Resource IDs to include, or namespace paths for namespaces, at most 100"	collectionFormat(multi)
// @Param			actorId		query		[]string	false	"Include changes made by these actors, at most 100"	collectionFormat(multi)
// @Param			limit		query		integer		false	"Maximum number of events to return (default 100, max 500)"
// @Param			wait		query		string		false	"How long to wait for a matching event when there are none left to return, such as 30s, the maximum. An empty page is returned when it expires, or sooner if the server shuts down"
// @Success		200			{object}	schemaapiopenapi.ListResourceEventsResponseJson
// @Failure		400			{object}	ErrorResponse
// @Failure		401			{object}	ErrorResponse
// @Failure		403			{object}	ErrorResponse
// @Failure		410			{object}	schemaapiopenapi.ResourceEventsGoneResponseJson
// @Failure		500			{object}	ErrorResponse
// @Security		BearerAuth
// @Router			/resource-events [get]
func (r *ResourceEventsRoutes) list(gctx *gin.Context) {
	ctx := gctx.Request.Context()
	val := auth.MustGetValidatorFromGinContext(gctx)

	fail := func(err *httperr.Error) {
		apgin.WriteError(gctx, r.logger, err)
		val.MarkErrorReturn()
	}

	var req ListResourceEventsRequestQueryParams
	if err := gctx.ShouldBindQuery(&req); err != nil {
		fail(httperr.RequestValidationErr(err, httperr.WithPublicErr(err)))
		return
	}

	limit := resourceEventDefaultLimit
	if req.Limit != nil {
		limit = *req.Limit
	}
	if limit < 1 || limit > resourceEventMaxLimit {
		fail(httperr.BadRequestf("limit must be between 1 and %d", resourceEventMaxLimit))
		return
	}

	wait, httpErr := parseResourceEventWait(req.Wait)
	if httpErr != nil {
		fail(httpErr)
		return
	}

	bounds, err := r.db.GetResourceEventBounds(ctx)
	if err != nil {
		fail(httperr.InternalServerError(httperr.WithInternalErr(err)))
		return
	}

	position, httpErr := r.startPosition(ctx, req, bounds)
	if httpErr != nil {
		fail(httpErr)
		return
	}
	if position.backward() && req.Wait != nil {
		// New events are only ever added at the other end.
		fail(httperr.BadRequest("wait cannot be used when reading newest first"))
		return
	}
	query, err := position.Filters.query()
	if err != nil {
		fail(httperr.BadRequestErr(err, httperr.WithPublicErr(err)))
		return
	}
	query.Limit = limit

	// A waiting request keeps the grants it started with. They can be out of
	// date by at most the longest wait.
	query.Grants = val.GetEffectiveResourceGrants(position.Filters.Namespace)
	permitted := position.Filters.permitted(query, query.Grants)

	expired := time.NewTimer(wait)
	defer expired.Stop()

	// Reading newest first is a single read of the window below the position.
	var events []database.ResourceEvent
	caughtUp := false
	if position.backward() {
		page, gone, err := r.readPageBefore(ctx, query, position.Before, bounds)
		if err != nil {
			fail(httperr.InternalServerError(httperr.WithInternalErr(err)))
			return
		}
		if gone != nil {
			apgin.APIJSON(gctx, http.StatusGone, *gone)
			val.MarkErrorReturn()
			return
		}
		events, position.Before = page.events, page.through
		caughtUp = position.Before <= bounds.Oldest
	}

	// Going forward, read once, and again after each publish while the reader has caught up
	// and nothing matched. A page that ends before the head is returned even
	// when empty, so one request never scans more than a window of old events.
	for !position.backward() {
		page, gone, err := r.readPage(ctx, query, position.After, bounds)
		if err != nil {
			fail(httperr.InternalServerError(httperr.WithInternalErr(err)))
			return
		}
		if gone != nil {
			apgin.APIJSON(gctx, http.StatusGone, *gone)
			val.MarkErrorReturn()
			return
		}

		events, position.After = page.events, page.through
		caughtUp = position.After >= bounds.Head
		if len(events) > 0 || !caughtUp || wait == 0 {
			break
		}

		next, err := r.awaitPublish(ctx, bounds.Head, expired.C)
		if err != nil {
			fail(httperr.InternalServerError(httperr.WithInternalErr(err)))
			return
		}
		if next == nil {
			break
		}
		bounds = next
	}

	token, err := position.encode()
	if err != nil {
		fail(httperr.InternalServerError(httperr.WithInternalErr(err)))
		return
	}

	val.MarkValidated()
	items := make([]schemaapi.ResourceEventJson, 0, len(events))
	for _, event := range events {
		// The query already applied the caller's grants. An event that fails
		// the authoritative check means the two disagree, so it is withheld.
		if err := val.ValidateNamespaceResourceId(event.Namespace, string(event.ResourceId)); err != nil {
			r.logger.ErrorContext(
				ctx,
				"resource event query returned an event the caller may not see",
				"sequence", event.Sequence,
				"error", err,
			)
			continue
		}
		items = append(items, resourceEventToJson(event))
	}

	apgin.APIJSON(gctx, http.StatusOK, schemaapi.NewListResourceEventsResponseJson(
		items,
		schemaapi.ResourceEventListMetaJson{
			Continue:  token,
			Head:      strconv.FormatInt(bounds.Head, 10),
			CaughtUp:  caughtUp,
			Permitted: permitted,
		},
	))
}

// startPosition returns where the request starts reading and with which
// filters, from its continue token or its other parameters.
func (r *ResourceEventsRoutes) startPosition(
	ctx context.Context,
	req ListResourceEventsRequestQueryParams,
	bounds *database.ResourceEventBounds,
) (resourceEventPosition, *httperr.Error) {
	filters := resourceEventFilters{
		Kinds:       req.Kinds,
		Changes:     req.Changes,
		Namespace:   req.Namespace,
		ResourceIds: req.ResourceIds,
		ActorIds:    req.ActorIds,
	}

	if req.Continue != nil {
		if req.After != nil || req.From != nil || req.Before != nil || !filters.isEmpty() {
			return resourceEventPosition{}, httperr.BadRequest("only limit and wait can be combined with continue")
		}
		position, err := decodeResourceEventPosition(*req.Continue)
		if err != nil {
			return resourceEventPosition{}, httperr.BadRequest("invalid continue token", httperr.WithInternalErr(err))
		}
		return position, nil
	}

	position := resourceEventPosition{Filters: filters}
	switch {
	case req.After != nil && req.From != nil:
		return position, httperr.BadRequest("after and from cannot be combined")

	case req.Before != nil && (req.After != nil || req.From != nil):
		return position, httperr.BadRequest("before cannot be combined with after or from")

	case req.Before != nil && *req.Before == resourceEventBeforeLatest:
		position.Before = bounds.Head + 1
		return position, nil

	case req.Before != nil:
		before, err := strconv.ParseInt(*req.Before, 10, 64)
		if err != nil || before < 1 {
			return position, httperr.BadRequest("before must be 'latest' or a sequence of 1 or more")
		}
		position.Before = before
		return position, nil

	case req.After != nil:
		after, err := strconv.ParseInt(*req.After, 10, 64)
		if err != nil || after < 0 {
			return position, httperr.BadRequest("after must be a sequence of 0 or more")
		}
		position.After = after

	case req.From != nil && *req.From == resourceEventFromLatest:
		position.After = bounds.Head
		return position, nil

	case req.From != nil:
		since, err := time.Parse(time.RFC3339Nano, *req.From)
		if err != nil {
			return position, httperr.BadRequest("from must be 'latest' or an RFC 3339 time", httperr.WithInternalErr(err))
		}

		first, found, err := r.db.FirstResourceEventSince(ctx, since)
		if err != nil {
			return position, httperr.InternalServerError(httperr.WithInternalErr(err))
		}

		// With no event that recent, start at the head. It was read first, so an
		// event published since then is still ahead of it.
		position.After = bounds.Head
		if found {
			position.After = min(first-1, bounds.Head)
		}

		return position, nil
	}

	// 0 asks for whatever is retained rather than claiming to have read up to
	// there, so it never fails for being too old.
	if position.After == 0 {
		position.After = bounds.Oldest - 1
	}

	return position, nil
}

// resourceEventPage is the result of reading one window of the stream.
type resourceEventPage struct {
	events []database.ResourceEvent

	// through is the position after the page. Every event between the request's
	// position and it has been read, including those that didn't match: up to
	// and including it going forward, or down to and including it going
	// backward.
	through int64
}

// readPage reads the events that match query after the given position, within
// one window. bounds must have been read before the call, so every event up to
// its head is visible and the position can safely move that far. When the
// retained stream doesn't cover the position, it returns the 410 response
// instead of a page.
func (r *ResourceEventsRoutes) readPage(
	ctx context.Context,
	query database.ResourceEventQuery,
	after int64,
	bounds *database.ResourceEventBounds,
) (*resourceEventPage, *schemaapi.ResourceEventsGoneResponseJson, error) {
	if after > bounds.Head {
		// Sequences only grow, so this position came from another stream, such as
		// before the database was restored from a backup.
		return nil, resourceEventsGone(bounds, "the position is past the newest event; resynchronize and start again"), nil
	}

	page := &resourceEventPage{through: min(after+r.window, bounds.Head)}
	if after < page.through {
		query.After = after
		query.Through = page.through

		var err error
		if page.events, err = r.db.ListResourceEvents(ctx, query); err != nil {
			return nil, nil, err
		}
	}

	// Retention can remove events at any time, so the oldest one is checked
	// after the read. Checking only before it could miss events removed in
	// between.
	retained, err := r.db.GetResourceEventBounds(ctx)
	if err != nil {
		return nil, nil, err
	}
	if after < retained.Oldest-1 {
		return nil, resourceEventsGone(retained, "events after the position are no longer retained; resynchronize and start again"), nil
	}

	// A full page may have left matches behind in the window. Otherwise the
	// whole window is covered, including rows that didn't match.
	if len(page.events) == query.Limit {
		page.through = page.events[len(page.events)-1].Sequence
	}

	return page, nil, nil
}

// readPageBefore reads the events that match query below the given position,
// newest first, within one window. Unlike readPage it doesn't mind when
// retention has removed events near the position: history simply ends sooner,
// and nothing the caller is entitled to expect is missing.
func (r *ResourceEventsRoutes) readPageBefore(
	ctx context.Context,
	query database.ResourceEventQuery,
	before int64,
	bounds *database.ResourceEventBounds,
) (*resourceEventPage, *schemaapi.ResourceEventsGoneResponseJson, error) {
	if before > bounds.Head+1 {
		// As in readPage, this position came from another stream.
		return nil, resourceEventsGone(bounds, "the position is past the newest event; start again"), nil
	}

	// Nothing below the oldest retained event can match, so the window stops
	// there. It is empty when the position is already at or below that event.
	after := max(before-1-r.window, bounds.Oldest-1)
	page := &resourceEventPage{through: before}
	if after >= before-1 {
		return page, nil, nil
	}

	query.After = after
	query.Through = before - 1
	query.Descending = true
	var err error
	if page.events, err = r.db.ListResourceEvents(ctx, query); err != nil {
		return nil, nil, err
	}

	// A full page may have left matches behind in the window.
	page.through = after + 1
	if len(page.events) == query.Limit {
		page.through = page.events[len(page.events)-1].Sequence
	}

	return page, nil, nil
}

// resourceEventsGone reports that the retained stream doesn't cover the
// reader's position, with the oldest sequence it could resume from.
func resourceEventsGone(
	bounds *database.ResourceEventBounds,
	message string,
) *schemaapi.ResourceEventsGoneResponseJson {
	return &schemaapi.ResourceEventsGoneResponseJson{
		Error:          message,
		OldestSequence: strconv.FormatInt(bounds.Oldest, 10),
	}
}

// resourceEventToJson converts a stored event to its API form.
func resourceEventToJson(event database.ResourceEvent) schemaapi.ResourceEventJson {
	kind, ok := resourceEventKinds[event.Kind]
	if !ok {
		// Every kind is mapped, which a test checks. If one is missed, the
		// recorded name is still more useful than failing the whole stream.
		kind = meta.Kind(event.Kind)
	}

	resource := meta.ObjectReference{
		APIVersion: meta.APIVersionV1Alpha1,
		Kind:       kind,
		ID:         string(event.ResourceId),
		Namespace:  event.Namespace,
	}
	if event.Kind == database.ResourceChangeKindNamespace {
		// A namespace is referenced by its path as the id. Its own path isn't
		// the namespace that contains it, so Namespace is left out.
		resource.ID, resource.Namespace = event.Namespace, ""
	}

	var changes []schemaapi.ResourceEventChange
	for _, aspect := range resourceEventAspects {
		if event.Aspects&aspect.aspect != 0 {
			changes = append(changes, aspect.name)
		}
	}

	result := schemaapi.ResourceEventJson{
		TypeMeta: meta.NewTypeMeta(schemaapi.ResourceEventKind),
		Metadata: schemaapi.ResourceEventMetaJson{
			Sequence:    strconv.FormatInt(event.Sequence, 10),
			OccurredAt:  event.OccurredAt.UTC(),
			PublishedAt: event.PublishedAt.UTC(),
		},
		Resource: resource,
		Changes:  changes,
	}

	if !event.ActorId.IsNil() {
		actor := idObjectReference(actorschema.ActorKind, event.ActorId.String())
		result.Actor = &actor
	}

	return result
}

// NewResourceEventsRoutes constructs the resource event stream routes. redis
// carries the notifications that wake waiting requests; when it is nil they
// poll. Register OnHttpServerShutdown with the server.
func NewResourceEventsRoutes(
	authService auth.A,
	db database.DB,
	redis apredis.Client,
	logger *slog.Logger,
) *ResourceEventsRoutes {
	if logger == nil {
		logger = slog.Default()
	}

	return &ResourceEventsRoutes{
		authService:  authService,
		db:           db,
		logger:       logger,
		notifier:     newResourceEventNotifier(redis),
		window:       resourceEventWindow,
		pollInterval: resourceEventPollInterval,
	}
}

// OnHttpServerShutdown does what these routes need when the HTTP server serving
// them begins a graceful shutdown. Register it with
// http.Server.RegisterOnShutdown. It can be called more than once.
//
// It answers every waiting request with an empty page and makes later ones
// return without waiting. The shutdown waits for open requests and gives up
// after a few seconds, which is less than a request can wait.
func (r *ResourceEventsRoutes) OnHttpServerShutdown() {
	r.notifier.stop()
}

// Register mounts the resource event stream on g.
func (r *ResourceEventsRoutes) Register(g gin.IRouter) {
	g.GET(
		"/resource-events",
		r.authService.
			NewRequiredBuilder().
			ForResource("resource-events").
			ForVerb("list").
			Build(),
		r.list,
	)
}
