package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/rmorlok/authproxy/cmd/cli/config"
	"github.com/rmorlok/authproxy/internal/cli/apiclient"
	"github.com/spf13/cobra"
)

const (
	// resourceEventsWait is how long a request waits for new events, the
	// longest the server allows.
	resourceEventsWait = 30 * time.Second

	// resourceEventsRequestTimeout leaves time for a response after a full wait.
	resourceEventsRequestTimeout = resourceEventsWait + 15*time.Second

	// resourceEventsPageLimit is the most events per request, the server's
	// maximum, so that catching up takes few requests.
	resourceEventsPageLimit = 500

	// resourceEventsMinRetry and resourceEventsMaxRetry bound the pause before a
	// failed request is repeated. It doubles with each failure in a row.
	resourceEventsMinRetry = time.Second
	resourceEventsMaxRetry = 30 * time.Second
)

// cmdResourceEvents groups operations on the resource event stream.
func cmdResourceEvents() *cobra.Command {
	cmd := &cobra.Command{Use: "resource-events", Short: "Read the resource event stream"}
	cmd.AddCommand(cmdResourceEventsTail())
	return cmd
}

// cmdResourceEventsTail follows the resource event stream and prints each event
// as a line of JSON. It is also the reference for how a host application should
// consume the stream.
func cmdResourceEventsTail() *cobra.Command {
	var (
		tail resourceEventsTail

		from, after, namespace                string
		kinds, changes, resourceIDs, actorIDs []string
	)

	cmd := &cobra.Command{
		Use:   "tail",
		Short: "Follow the resource event stream",
		Long: `Print published resource changes as JSON lines, oldest first, and keep
following the stream until interrupted.

Starts at the oldest retained event unless --from or --after is set. With
--position-file, the position is saved after each page is printed, and the next
run with the same filters resumes from it.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
	}
	resolver := config.WithConfigParams(cmd)

	cmd.Flags().StringVar(&from, "from", "", "Start at 'latest', for new events only, or at an RFC 3339 time. Ignored when resuming from a position file")
	// A string, because the integer flags read a leading zero as octal and the
	// endpoint reads sequences as decimal.
	cmd.Flags().StringVar(&after, "after", "", "Start after this sequence. Ignored when resuming from a position file")
	cmd.MarkFlagsMutuallyExclusive("from", "after")

	// These are arrays rather than comma-separated slices because a slice drops
	// an empty value, which would silently remove the filter.
	cmd.Flags().StringArrayVar(&kinds, "kind", nil, "Only include this resource kind, such as Connection (repeatable)")
	cmd.Flags().StringArrayVar(&changes, "changes", nil, "Only include events with this change, such as created (repeatable, matches any)")
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "Only include events in namespaces that match, such as root.acme.**")
	cmd.Flags().StringArrayVar(&resourceIDs, "resource-id", nil, "Only include this resource ID, or path for a namespace (repeatable)")
	// Not named after the actorId parameter, because --actorId already selects
	// who signs the requests.
	cmd.Flags().StringArrayVar(&actorIDs, "changed-by", nil, "Only include changes made by this actor ID (repeatable)")

	cmd.Flags().StringVar(&tail.positionFile, "position-file", "", "Save the position in this file and resume from it")
	cmd.Flags().BoolVar(&tail.follow, "follow", true, "Keep waiting for new events. With --follow=false, exit once caught up")

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		// Only flags that were given become parameters. An empty value is most
		// likely an unset shell variable, so it isn't taken as no filter.
		tail.filters, tail.start = url.Values{}, url.Values{}
		for _, param := range []struct {
			flag, name string
			values     []string
			target     url.Values
		}{
			{"kind", "kind", kinds, tail.filters},
			{"changes", "changes", changes, tail.filters},
			{"namespace", "namespace", []string{namespace}, tail.filters},
			{"resource-id", "resourceId", resourceIDs, tail.filters},
			{"changed-by", "actorId", actorIDs, tail.filters},
			{"from", "from", []string{from}, tail.start},
			{"after", "after", []string{after}, tail.start},
		} {
			if !cmd.Flags().Changed(param.flag) {
				continue
			}
			for _, value := range param.values {
				if value == "" {
					return fmt.Errorf("--%s cannot be empty", param.flag)
				}
			}
			param.target[param.name] = param.values
		}
		if cmd.Flags().Changed("after") {
			if sequence, err := strconv.ParseInt(after, 10, 64); err != nil || sequence < 0 {
				return errors.New("--after must be a sequence of 0 or more")
			}
		}
		if cmd.Flags().Changed("position-file") && tail.positionFile == "" {
			return errors.New("--position-file cannot be empty")
		}

		client, err := resolver.ResolveApplyClient(resourceEventsRequestTimeout)
		if err != nil {
			return err
		}
		tail.list = client.ListResourceEvents
		tail.out = cmd.OutOrStdout()
		tail.log = cmd.ErrOrStderr()
		tail.minRetry = resourceEventsMinRetry

		// The first signal ends the loop between pages, so the saved position
		// matches what was printed. A second one stops the process at once, in
		// case whatever reads the output has stalled.
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		context.AfterFunc(ctx, stop)

		return tail.run(ctx)
	}

	return cmd
}

// resourceEventsTail copies the resource event stream to a writer, one event
// per line. An event is printed before the position after it is saved, so a
// crash can repeat events but never skip them.
type resourceEventsTail struct {
	// list reads one page of the stream.
	list func(context.Context, url.Values) (*apiclient.ResourceEventsPage, error)

	// filters select events. start is the from or after parameter, which only
	// applies when there is no saved position.
	filters, start url.Values

	// positionFile is where the position is kept, or empty to not keep it.
	positionFile string

	// follow keeps reading after the end of the stream is reached.
	follow bool

	// out receives the events and log everything else.
	out, log io.Writer

	// minRetry is resourceEventsMinRetry except in tests.
	minRetry time.Duration
}

// run reads the stream until ctx ends, which isn't an error, or until it has
// caught up when it doesn't follow. A failure before the first page is returned,
// since it is likely a configuration mistake. Once following, it retries the
// failures that can pass.
func (t *resourceEventsTail) run(ctx context.Context) error {
	var position string
	if t.positionFile != "" {
		var err error
		if position, err = loadResourceEventPosition(t.positionFile, t.filters); err != nil {
			return err
		}
		if position != "" && len(t.start) > 0 {
			fmt.Fprintf(t.log, "resuming from %s; --from and --after are ignored\n", t.positionFile)
		}
	}

	connected := false
	retry := t.minRetry
	for ctx.Err() == nil {
		// A first request without a position doesn't wait, so that the position
		// is saved right away. Otherwise a consumer that starts at latest and
		// stops during the wait would later start at a newer latest and miss
		// the events in between.
		wait := t.follow && position != ""

		started := time.Now()
		page, err := t.list(ctx, t.query(position, wait))
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			if !connected || !t.follow || !isTransientResourceEventsError(err) {
				return t.explain(err, position)
			}
			fmt.Fprintf(t.log, "%v; retrying in %s\n", err, retry)
			sleepContext(ctx, retry)
			retry = min(2*retry, resourceEventsMaxRetry)
			continue
		}
		connected, retry = true, t.minRetry

		// The page is finished even when interrupted meanwhile, so that what was
		// printed and the saved position agree.
		if err := t.print(page.Items); err != nil {
			return err
		}
		if position != page.Metadata.Continue {
			position = page.Metadata.Continue
			if t.positionFile != "" {
				if err := saveResourceEventPosition(t.positionFile, position, t.filters); err != nil {
					return err
				}
			}
		}

		if !page.Metadata.CaughtUp {
			continue
		}
		if !t.follow {
			return nil
		}

		// A server that is shutting down answers without waiting. The pause
		// keeps that from turning into a busy loop.
		if wait && len(page.Items) == 0 && time.Since(started) < t.minRetry {
			sleepContext(ctx, t.minRetry)
		}
	}

	return nil
}

// query returns the parameters of the next request. A position already carries
// the filters, which the endpoint refuses to take a second time.
func (t *resourceEventsTail) query(position string, wait bool) url.Values {
	query := url.Values{"limit": {strconv.Itoa(resourceEventsPageLimit)}}
	if position != "" {
		query.Set("continue", position)
	} else {
		for _, params := range []url.Values{t.start, t.filters} {
			for name, values := range params {
				query[name] = values
			}
		}
	}
	if wait {
		query.Set("wait", resourceEventsWait.String())
	}
	return query
}

// print writes a page of events in one write, each on its own line.
func (t *resourceEventsTail) print(events []json.RawMessage) error {
	if len(events) == 0 {
		return nil
	}

	var lines bytes.Buffer
	for _, event := range events {
		if err := json.Compact(&lines, event); err != nil {
			return apiclient.ErrInvalidResourceEventsResponse
		}
		lines.WriteByte('\n')
	}

	if _, err := t.out.Write(lines.Bytes()); err != nil {
		return fmt.Errorf("cannot write events: %w", err)
	}
	return nil
}

// explain adds what to do about an error that ends the command.
func (t *resourceEventsTail) explain(err error, position string) error {
	var apiErr *apiclient.APIError
	if !errors.As(err, &apiErr) {
		return err
	}

	switch {
	case apiErr.StatusCode == http.StatusGone:
		// The new position comes first. Taken after resynchronizing, it would
		// skip whatever changed in between. It goes to another file so that a
		// failed attempt still ends here the next time.
		advice := "resume from NEW_FILE"
		if t.positionFile != "" {
			advice = "replace " + t.positionFile + " with NEW_FILE"
		}
		return fmt.Errorf(
			"events after this position are no longer available, so some were missed; "+
				"take a new position with --from latest --follow=false --position-file NEW_FILE and the same filters, "+
				"then resynchronize, and only then %s: %w",
			advice, err,
		)
	case apiErr.StatusCode == http.StatusBadRequest && position == "":
		return fmt.Errorf("the server rejected the request; check the filters, the starting position and the API URL: %w", err)
	case apiErr.StatusCode == http.StatusForbidden:
		return fmt.Errorf("the resource-events:list permission is required: %w", err)
	}
	return err
}

// isTransientResourceEventsError reports whether repeating a request can
// succeed: it didn't reach the server or its response was lost, or the server
// was overloaded or failed.
func isTransientResourceEventsError(err error) bool {
	if errors.Is(err, apiclient.ErrInvalidResourceEventsResponse) {
		return false
	}

	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= http.StatusInternalServerError ||
			apiErr.StatusCode == http.StatusTooManyRequests
	}
	return true
}

// sleepContext pauses for d, or until ctx ends.
func sleepContext(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
