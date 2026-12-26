package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/cli/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeEventStream answers list requests from a stream of numbered events. Its
// continue tokens are "t<sequence>".
type fakeEventStream struct {
	// head is the newest sequence and pageSize the most events per page.
	head, pageSize int

	// queries records every request, and before runs ahead of the numbered
	// request (from 1). An error it returns is the request's result.
	queries []url.Values
	before  func(request int) error
}

// list serves one page. It never waits: a test that needs more events adds them
// in before.
func (s *fakeEventStream) list(_ context.Context, query url.Values) (*apiclient.ResourceEventsPage, error) {
	s.queries = append(s.queries, query)
	if s.before != nil {
		if err := s.before(len(s.queries)); err != nil {
			return nil, err
		}
	}

	position := 0
	if token := query.Get("continue"); token != "" {
		position, _ = strconv.Atoi(strings.TrimPrefix(token, "t"))
	} else if query.Get("from") == "latest" {
		position = s.head
	}

	page := &apiclient.ResourceEventsPage{}
	for position < s.head && len(page.Items) < s.pageSize {
		position++
		page.Items = append(page.Items, json.RawMessage(strconv.Itoa(position)))
	}
	page.Metadata.Continue = fmt.Sprintf("t%d", position)
	page.Metadata.CaughtUp = position == s.head
	return page, nil
}

// newTestTail returns a tail of stream with a position file in a new directory,
// and the buffers that receive its output and diagnostics.
func newTestTail(t *testing.T, stream *fakeEventStream) (tail *resourceEventsTail, out, log *bytes.Buffer) {
	t.Helper()
	out, log = &bytes.Buffer{}, &bytes.Buffer{}
	return &resourceEventsTail{
		list:         stream.list,
		positionFile: filepath.Join(t.TempDir(), "position.json"),
		out:          out,
		log:          log,
		minRetry:     time.Millisecond,
	}, out, log
}

// savedPosition returns the continue token in the tail's position file.
func savedPosition(t *testing.T, tail *resourceEventsTail) string {
	t.Helper()
	token, err := loadResourceEventPosition(tail.positionFile, tail.filters)
	require.NoError(t, err)
	return token
}

// writerFunc adapts a function to io.Writer.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// TestResourceEventsTailResumes checks that consecutive runs with one position
// file print every event exactly once.
func TestResourceEventsTailResumes(t *testing.T) {
	stream := &fakeEventStream{head: 5, pageSize: 2}
	tail, out, _ := newTestTail(t, stream)

	// The first run reads several pages and exits once it has caught up.
	require.NoError(t, tail.run(context.Background()))
	assert.Equal(t, "1\n2\n3\n4\n5\n", out.String())

	// The next one prints only what was published since.
	out.Reset()
	stream.head = 8
	require.NoError(t, tail.run(context.Background()))
	assert.Equal(t, "6\n7\n8\n", out.String())

	// With nothing new it prints nothing.
	out.Reset()
	require.NoError(t, tail.run(context.Background()))
	assert.Empty(t, out.String())

	// The position is private to its owner, with no temporary files left over.
	info, err := os.Stat(tail.positionFile)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
	entries, err := os.ReadDir(filepath.Dir(tail.positionFile))
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

// TestResourceEventsTailFromLatest checks that a consumer of new events only
// saves its position before it waits. An event published while it is stopped
// would otherwise be skipped.
func TestResourceEventsTailFromLatest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := &fakeEventStream{head: 5, pageSize: 10}
	tail, out, log := newTestTail(t, stream)
	tail.follow = true
	tail.start = url.Values{"from": {"latest"}}

	// It is interrupted during its first wait, before seeing any event.
	stream.before = func(request int) error {
		if request == 2 {
			assert.Equal(t, "t5", savedPosition(t, tail))
			cancel()
			return ctx.Err()
		}
		return nil
	}
	require.NoError(t, tail.run(ctx))
	require.Len(t, stream.queries, 2)
	assert.False(t, stream.queries[0].Has("wait"))
	assert.Equal(t, "30s", stream.queries[1].Get("wait"))

	// An event published meanwhile is printed by the next run, which ignores
	// from and says so.
	stream.head, stream.before = 6, nil
	tail.follow = false
	require.NoError(t, tail.run(context.Background()))
	assert.Equal(t, "6\n", out.String())
	assert.Contains(t, log.String(), "--from and --after are ignored")
}

// TestResourceEventsTailInterrupted checks that an interrupt while a page is
// being printed still saves the position after it.
func TestResourceEventsTailInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := &fakeEventStream{head: 5, pageSize: 2}
	tail, out, _ := newTestTail(t, stream)
	tail.follow = true
	tail.out = writerFunc(func(p []byte) (int, error) {
		cancel()
		return out.Write(p)
	})

	require.NoError(t, tail.run(ctx))
	assert.Equal(t, "1\n2\n", out.String())
	assert.Equal(t, "t2", savedPosition(t, tail))
	assert.Len(t, stream.queries, 1)
}

// TestResourceEventsTailOutputFails checks that events which couldn't be
// printed are not marked as read.
func TestResourceEventsTailOutputFails(t *testing.T) {
	stream := &fakeEventStream{head: 4, pageSize: 2}
	tail, _, _ := newTestTail(t, stream)

	// The first page is written and the second is not.
	writes := 0
	tail.out = writerFunc(func(p []byte) (int, error) {
		if writes++; writes == 2 {
			return 0, errors.New("disk full")
		}
		return len(p), nil
	})

	require.ErrorContains(t, tail.run(context.Background()), "disk full")
	assert.Equal(t, "t2", savedPosition(t, tail))
}

// TestResourceEventsTailRetries checks which failures end the command and which
// are retried from the same position.
func TestResourceEventsTailRetries(t *testing.T) {
	status := func(code int) error { return &apiclient.APIError{StatusCode: code} }

	// Once connected, failures that can pass are retried without repeating or
	// skipping events.
	for _, failure := range []error{
		apiclient.ErrRequestFailed,
		context.DeadlineExceeded,
		status(http.StatusBadGateway),
		status(http.StatusTooManyRequests),
	} {
		t.Run("retries "+failure.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stream := &fakeEventStream{head: 4, pageSize: 2}
			tail, out, log := newTestTail(t, stream)
			tail.follow = true
			stream.before = func(request int) error {
				switch request {
				case 2, 3:
					return failure
				case 5:
					cancel()
				}
				return nil
			}

			require.NoError(t, tail.run(ctx))
			assert.Equal(t, "1\n2\n3\n4\n", out.String())
			assert.Equal(t, 2, strings.Count(log.String(), "retrying in"))
			assert.Equal(t, "t2", stream.queries[3].Get("continue"))
		})
	}

	// Others end the command, with the position kept and advice where there is
	// some to give.
	for _, tc := range []struct {
		failure error
		want    string
	}{
		{status(http.StatusGone), "--from latest --follow=false --position-file NEW_FILE and the same filters, then resynchronize, and only then replace "},
		{status(http.StatusForbidden), "resource-events:list"},
		{status(http.StatusUnauthorized), "HTTP 401"},
		{apiclient.ErrInvalidResourceEventsResponse, "invalid resource events response"},
	} {
		t.Run("ends on "+tc.failure.Error(), func(t *testing.T) {
			stream := &fakeEventStream{head: 4, pageSize: 2}
			tail, _, _ := newTestTail(t, stream)
			tail.follow = true
			stream.before = func(request int) error {
				if request == 2 {
					return tc.failure
				}
				return nil
			}

			err := tail.run(context.Background())
			require.ErrorIs(t, err, tc.failure)
			assert.ErrorContains(t, err, tc.want)
			assert.Equal(t, "t2", savedPosition(t, tail))
		})
	}

	// A failure on the first request is likely a wrong setting, so it isn't
	// retried either.
	t.Run("ends on a failed first request", func(t *testing.T) {
		stream := &fakeEventStream{before: func(int) error { return apiclient.ErrRequestFailed }}
		tail, _, _ := newTestTail(t, stream)
		tail.follow = true
		require.ErrorIs(t, tail.run(context.Background()), apiclient.ErrRequestFailed)
		assert.Len(t, stream.queries, 1)
	})
}

// TestResourceEventsTailCommand runs the command against an HTTP server to
// check its parameters, its output and the filters saved with the position.
func TestResourceEventsTailCommand(t *testing.T) {
	var requests atomic.Int32
	var queries [2]url.Values
	endpoint := toolReadServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/resource-events", r.URL.Path)
		request := int(requests.Add(1))
		if !assert.LessOrEqual(t, request, len(queries)) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		queries[request-1] = r.URL.Query()
		if request == 1 {
			// The event is spread over lines and has a field this client doesn't
			// know.
			fmt.Fprint(w, `{"metadata":{"continue":"one","caughtUp":true},"items":[{
				"kind": "ResourceEvent", "future": 9007199254740993
			}]}`)
			return
		}
		fmt.Fprint(w, `{"metadata":{"continue":"two","caughtUp":true},"items":[]}`)
	})

	path := filepath.Join(t.TempDir(), "position.json")
	tailArgs := func(filters ...string) []string {
		return append([]string{"tail", "--follow=false", "--from=latest", "--position-file", path}, filters...)
	}

	// The first run sends the start and every filter. The event is printed whole
	// on one line.
	out, err := runToolRead(t, cmdResourceEvents(), endpoint, tailArgs(
		"--kind=Connection", "--kind=ToolSet", "--changes=created", "--namespace=root.acme.**",
		"--resource-id=cxn_1", "--changed-by=act_1",
	)...)
	require.NoError(t, err)
	assert.Equal(t, `{"kind":"ResourceEvent","future":9007199254740993}`+"\n", out)
	assert.Equal(t, url.Values{
		"from":       {"latest"},
		"kind":       {"Connection", "ToolSet"},
		"changes":    {"created"},
		"namespace":  {"root.acme.**"},
		"resourceId": {"cxn_1"},
		"actorId":    {"act_1"},
		"limit":      {"500"},
	}, queries[0])

	// The next run resumes with the token alone. The order of the filters
	// doesn't matter.
	_, err = runToolRead(t, cmdResourceEvents(), endpoint, tailArgs(
		"--kind=ToolSet", "--kind=Connection", "--changes=created", "--namespace=root.acme.**",
		"--resource-id=cxn_1", "--changed-by=act_1",
	)...)
	require.NoError(t, err)
	assert.Equal(t, url.Values{"continue": {"one"}, "limit": {"500"}}, queries[1])

	// Other filters are refused, since the saved token would override them.
	_, err = runToolRead(t, cmdResourceEvents(), endpoint, tailArgs("--kind=Connection")...)
	require.ErrorContains(t, err, "different filters")

	// An empty value is refused rather than dropping the filter.
	for _, flag := range []string{"kind", "changes", "namespace", "resource-id", "changed-by", "from", "after", "position-file"} {
		_, err = runToolRead(t, cmdResourceEvents(), endpoint, "tail", "--"+flag+"=")
		require.ErrorContains(t, err, "--"+flag+" cannot be empty")
	}

	// A file that isn't a saved position is reported and left alone.
	require.NoError(t, os.WriteFile(path, []byte("notes"), 0600))
	_, err = runToolRead(t, cmdResourceEvents(), endpoint, tailArgs()...)
	require.ErrorContains(t, err, "is not a resource event position file")

	// None of the refused runs sent a request.
	assert.EqualValues(t, 2, requests.Load())
}

// TestResourceEventsTailAfter checks that a sequence is decimal even with
// leading zeros, as it is for the endpoint, and that others are refused.
func TestResourceEventsTailAfter(t *testing.T) {
	var sent []string
	endpoint := toolReadServer(t, func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.URL.Query().Get("after"))
		fmt.Fprint(w, `{"metadata":{"continue":"one","caughtUp":true},"items":[]}`)
	})

	// Neither value is read as octal, in which 008 doesn't exist.
	for _, after := range []string{"0", "010", "008"} {
		_, err := runToolRead(t, cmdResourceEvents(), endpoint, "tail", "--follow=false", "--after="+after)
		require.NoError(t, err)
	}
	assert.Equal(t, []string{"0", "010", "008"}, sent)

	// These fail before a request is made.
	for _, after := range []string{"-1", "0x10", "latest"} {
		_, err := runToolRead(t, cmdResourceEvents(), endpoint, "tail", "--after="+after)
		require.ErrorContains(t, err, "--after must be a sequence")
	}
	assert.Len(t, sent, 3)
}

// TestResourceEventsTailRecovery follows the advice given for an expired
// position and checks that a change made while resynchronizing isn't missed.
func TestResourceEventsTailRecovery(t *testing.T) {
	stream := &fakeEventStream{head: 10, pageSize: 5}
	tail, out, _ := newTestTail(t, stream)
	tail.start = url.Values{"from": {"latest"}}

	// Taking the new position prints nothing and exits.
	require.NoError(t, tail.run(context.Background()))
	assert.Empty(t, out.String())

	// A resource changes during the rebuild. Resuming afterwards prints it.
	stream.head = 11
	require.NoError(t, tail.run(context.Background()))
	assert.Equal(t, "11\n", out.String())
}

// TestResourceEventsTailRejectsPageWithoutPosition checks that a response
// without a position fails, because continuing would start the stream again.
func TestResourceEventsTailRejectsPageWithoutPosition(t *testing.T) {
	endpoint := toolReadServer(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"metadata":{"caughtUp":false},"items":[]}`)
	})
	_, err := runToolRead(t, cmdResourceEvents(), endpoint, "tail")
	require.ErrorIs(t, err, apiclient.ErrInvalidResourceEventsResponse)
}
