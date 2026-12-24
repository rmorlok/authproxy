package rawproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apauth/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubAuthorizer stamps a fixed bearer token so tests can assert that
// signing happens without setting up the real key plumbing.
func stubAuthorizer(token string) func(*http.Request) error {
	signer := jwt.NewSigner(token)
	return func(req *http.Request) error {
		signer.SignAuthHeader(req)
		return nil
	}
}

// TestRawProxyHandler_DerivesUpstreamFromBase covers the common path —
// caller hits /v1/foo, --upstream-base is https://upstream/, handler
// sets X-AuthProxy-Upstream-URL to https://upstream/v1/foo and signs
// the outbound request before forwarding to the AuthProxy server.
func TestRawProxyHandler_DerivesUpstreamFromBase(t *testing.T) {
	// Fake AuthProxy /_proxyRaw server. The handler's outbound request
	// lands here; we assert the envelope and echo a small body back.
	authproxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/connections/cxn_test/_proxyRaw", r.URL.Path)
		assert.Equal(t, "https://upstream.example.com/v1/foo?q=1", r.Header.Get("X-AuthProxy-Upstream-URL"))
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		assert.Equal(t, "ap-curl-test", r.Header.Get("X-Caller"))
		body, _ := io.ReadAll(r.Body)
		assert.Equal(t, "hello", string(body))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer authproxy.Close()

	base, _ := url.Parse("https://upstream.example.com/")
	h := (Options{APIURL: authproxy.URL, ConnectionID: "cxn_test", UpstreamBase: base, Authorize: stubAuthorizer("test-token")}).Handler()

	req := httptest.NewRequest(http.MethodPost, "/v1/foo?q=1", strings.NewReader("hello"))
	req.Header.Set("X-Caller", "ap-curl-test")
	rr := httptest.NewRecorder()
	h(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
	assert.Equal(t, `{"ok":true}`, rr.Body.String())
}

// TestRawProxyHandler_HeaderSuppliedUpstream covers the case where no
// --upstream-base is configured: the caller carries the envelope
// header through unchanged.
func TestRawProxyHandler_HeaderSuppliedUpstream(t *testing.T) {
	gotUpstream := ""
	authproxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUpstream = r.Header.Get("X-AuthProxy-Upstream-URL")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer authproxy.Close()

	h := (Options{APIURL: authproxy.URL, ConnectionID: "cxn_abc", UpstreamBase: nil, Authorize: stubAuthorizer("t")}).Handler()
	req := httptest.NewRequest(http.MethodGet, "/anything", nil)
	req.Header.Set("X-AuthProxy-Upstream-URL", "https://other.example.com/explicit")
	rr := httptest.NewRecorder()
	h(rr, req)

	assert.Equal(t, http.StatusNoContent, rr.Code)
	assert.Equal(t, "https://other.example.com/explicit", gotUpstream)
}

// TestRawProxyHandler_MissingUpstreamReturns502 covers operator error:
// no --upstream-base, no caller-supplied header. The handler refuses
// rather than guessing.
func TestRawProxyHandler_MissingUpstreamReturns502(t *testing.T) {
	h := (Options{APIURL: "http://does-not-matter", ConnectionID: "cxn_abc", Authorize: stubAuthorizer("t")}).Handler()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	rr := httptest.NewRecorder()
	h(rr, req)
	assert.Equal(t, http.StatusBadGateway, rr.Code)
}

// TestRawProxyHandler_AuthorizationFailure verifies failed credential reads
// prevent upstream requests and keep sensitive error details out of responses.
func TestRawProxyHandler_AuthorizationFailure(t *testing.T) {
	var requests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer api.Close()
	options := Options{
		APIURL:       api.URL,
		ConnectionID: "cxn_test",
		Authorize: func(req *http.Request) error {
			return errors.New("private token file could not be read")
		},
	}

	// Simulate a credential failure even when the caller supplies its own
	// authorization header. Neither credential nor request can escape.
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set(rawProxyEnvelopeHeader, "https://upstream.example.com/x")
	req.Header.Set("Authorization", "Bearer caller-token")
	w := httptest.NewRecorder()
	options.Handler()(w, req)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, "ap proxy: could not obtain AuthProxy credentials\n", w.Body.String())
	assert.Zero(t, requests.Load())
}

// TestRawProxyHandler_EscapesConnectionID verifies the connection identity
// stays inside the route segment even when it contains URL delimiters.
func TestRawProxyHandler_EscapesConnectionID(t *testing.T) {
	const id = "cxn_test?query=1#fragment%"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/connections/"+id+"/_proxyRaw", r.URL.Path)
		assert.Equal(t, "/api/v1/connections/"+url.PathEscape(id)+"/_proxyRaw", r.URL.EscapedPath())
		assert.Empty(t, r.URL.RawQuery)
		assert.Equal(t, "Bearer t", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer api.Close()
	options := Options{APIURL: api.URL, ConnectionID: id, Authorize: stubAuthorizer("t")}
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("X-AuthProxy-Upstream-URL", "https://example.test/x")
	w := httptest.NewRecorder()
	options.Handler()(w, req)
	require.Equal(t, http.StatusNoContent, w.Code)
}

// TestRawProxyHandler_StreamsChunkedResponse proves the SSE-shaped path:
// upstream emits tokens with explicit flushes, each one must reach the
// client before the next is emitted. If the proxy buffered the full
// response the loop would deadlock.
func TestRawProxyHandler_StreamsChunkedResponse(t *testing.T) {
	tokens := []string{"data: a\n\n", "data: b\n\n", "data: c\n\n"}

	authproxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for _, tok := range tokens {
			_, _ = w.Write([]byte(tok))
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer authproxy.Close()

	base, _ := url.Parse("https://upstream.example.com")
	h := (Options{APIURL: authproxy.URL, ConnectionID: "cxn_sse", UpstreamBase: base, Authorize: stubAuthorizer("t")}).Handler()

	// Serve the handler on a real socket so we can drive a real
	// streaming client against it.
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/stream")
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	// Read each token with a tight deadline. If the response were
	// buffered we'd block until upstream closed.
	reader := bufio.NewReader(resp.Body)
	for i := range tokens {
		deadline := time.Now().Add(2 * time.Second)
		// Pull "data: x\n\n" — two lines.
		for j := 0; j < 2; j++ {
			done := make(chan struct {
				line string
				err  error
			}, 1)
			go func() {
				l, err := reader.ReadString('\n')
				done <- struct {
					line string
					err  error
				}{l, err}
			}()
			select {
			case r := <-done:
				require.NoErrorf(t, r.err, "token %d line %d", i, j)
			case <-time.After(time.Until(deadline)):
				t.Fatalf("token %d line %d: stream stalled — handler is buffering", i, j)
			}
		}
	}
}

// TestRawProxyHandler_ResponseBeforeUploadCompletes checks the CLI's HTTP/1 hop
// forwards early evidence headers without draining or closing a pending upload.
// Keeping the 64 KiB upload below net/http's automatic drain limit makes a
// missing EnableFullDuplex call block on the deliberately withheld suffix.
func TestRawProxyHandler_ResponseBeforeUploadCompletes(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		name := "known length"
		if chunked {
			name = "chunked"
		}
		t.Run(name, func(t *testing.T) {
			assertRawProxyResponseBeforeUploadCompletes(t, chunked)
		})
	}
}

// assertRawProxyResponseBeforeUploadCompletes gates the caller's upload until
// response headers arrive, then checks that both complete bodies survive.
func assertRawProxyResponseBeforeUploadCompletes(t *testing.T, chunked bool) {
	t.Helper()
	prefix := bytes.Repeat([]byte("p"), 16<<10)
	suffix := bytes.Repeat([]byte("s"), 48<<10)
	wantUpload := append(append([]byte(nil), prefix...), suffix...)
	const responseBody = "complete response through the CLI proxy"
	type upstreamResult struct {
		body          []byte
		contentLength int64
		err           error
	}
	upstreamDone := make(chan upstreamResult, 1)
	upstreamHeaders := make(chan struct{}, 1)
	authproxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Model the AuthProxy server returning evidence while the upload is open.
		result := upstreamResult{contentLength: r.ContentLength}
		defer func() { upstreamDone <- result }()
		controller := http.NewResponseController(w)
		if result.err = controller.EnableFullDuplex(); result.err != nil {
			return
		}
		result.body = make([]byte, len(prefix))
		if _, result.err = io.ReadFull(r.Body, result.body); result.err != nil {
			return
		}
		w.Header().Set("X-AuthProxy-Send-Evidence", "sent")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		if result.err = controller.Flush(); result.err != nil {
			return
		}
		upstreamHeaders <- struct{}{}
		var tail []byte
		tail, result.err = io.ReadAll(r.Body)
		result.body = append(result.body, tail...)
		if result.err == nil {
			_, result.err = io.WriteString(w, responseBody)
		}
	}))
	defer authproxy.Close()
	base, err := url.Parse("https://upstream.example.com")
	require.NoError(t, err)
	srv := httptest.NewServer((Options{APIURL: authproxy.URL, ConnectionID: "cxn_duplex", UpstreamBase: base, Authorize: stubAuthorizer("t")}).Handler())
	defer srv.Close()

	// Send a prefix through a real client, withholding the rest until headers
	// return. Cancellation and pipe closure bound cleanup on assertion failures.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/upload", reader)
	require.NoError(t, err)
	req.ContentLength = int64(len(wantUpload))
	if chunked {
		req.ContentLength = -1
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	uploadDone := make(chan error, 1)
	go func() {
		_, err := writer.Write(prefix)
		if err == nil {
			select {
			case <-release:
				_, err = writer.Write(suffix)
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
		_ = writer.CloseWithError(err)
		uploadDone <- err
	}()
	type responseResult struct {
		response *http.Response
		err      error
	}
	headerDone := make(chan responseResult, 1)
	go func() {
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		headerDone <- responseResult{resp, err}
	}()
	select {
	case <-upstreamHeaders:
	case failed := <-upstreamDone:
		t.Fatalf("AuthProxy fixture returned before flushing headers: %v", failed.err)
	case <-time.After(3 * time.Second):
		t.Fatal("AuthProxy fixture did not receive the prefix and flush headers")
	}

	// The remaining upload is still blocked, so these headers must not depend
	// on a first response body byte or on draining the inbound request body.
	var resp *http.Response
	select {
	case result := <-headerDone:
		require.NoError(t, result.err)
		resp = result.response
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, []string{"sent"}, resp.Header.Values("X-AuthProxy-Send-Evidence"))
	case <-time.After(3 * time.Second):
		t.Fatal("CLI response headers waited for the unfinished request upload")
	}
	unblock()

	// Once released, both framing modes must preserve every request and
	// response byte; the known-length/chunked choice also reaches AuthProxy.
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, responseBody, string(body))
	require.NoError(t, <-uploadDone)
	completed := <-upstreamDone
	require.NoError(t, completed.err)
	assert.Equal(t, req.ContentLength, completed.contentLength)
	assert.True(t, bytes.Equal(wantUpload, completed.body), "AuthProxy must receive the exact complete 64 KiB upload")
}

// TestRawProxyHandler_StripsHopByHopHeaders ensures we don't forward
// hop-by-hop framing across the proxy hop (RFC 7230 §6.1).
func TestRawProxyHandler_StripsHopByHopHeaders(t *testing.T) {
	got := http.Header{}
	authproxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer authproxy.Close()

	h := (Options{APIURL: authproxy.URL, ConnectionID: "cxn_x", UpstreamBase: nil, Authorize: stubAuthorizer("t")}).Handler()
	req := httptest.NewRequest(http.MethodGet, "/y", nil)
	req.Header.Set("X-AuthProxy-Upstream-URL", "https://upstream.example.com/y")
	req.Header.Set("Connection", "close")
	req.Header.Set("Keep-Alive", "timeout=5")
	req.Header.Set("X-Pass-Through", "yes")
	rr := httptest.NewRecorder()
	h(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Empty(t, got.Get("Keep-Alive"), "Keep-Alive must be stripped")
	assert.Equal(t, "yes", got.Get("X-Pass-Through"))
}

// TestStartListener_ShutdownClosesActiveStreams ensures a child that leaves
// an upstream request unfinished cannot keep the shared listener alive.
func TestStartListener_ShutdownClosesActiveStreams(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	t.Cleanup(api.Close)
	base, err := url.Parse("https://upstream.example.com")
	require.NoError(t, err)
	options := Options{
		APIURL:       api.URL,
		ConnectionID: "cxn_test",
		UpstreamBase: base,
		Authorize:    stubAuthorizer("t"),
	}
	listenURL, shutdown, err := options.StartListener("127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = shutdown(ctx)
	})

	// Leave a real HTTP request open until the relay closes its connection.
	requestCtx, cancelRequest := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelRequest()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, listenURL+"/stream", nil)
	require.NoError(t, err)
	requestDone := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(request)
		if resp != nil {
			_ = resp.Body.Close()
		}
		requestDone <- err
	}()
	select {
	case <-started:
	case <-requestCtx.Done():
		t.Fatal("upstream request did not start")
	}

	// Force the graceful shutdown deadline to expire. The relay must close
	// active streams and release the listener even though Shutdown fails.
	shutdownCtx, cancelShutdown := context.WithCancel(t.Context())
	cancelShutdown()
	require.ErrorIs(t, shutdown(shutdownCtx), context.Canceled)
	select {
	case <-canceled:
	case <-requestCtx.Done():
		t.Fatal("shutdown did not cancel the upstream request")
	}
	select {
	case err := <-requestDone:
		require.Error(t, err)
	case <-requestCtx.Done():
		t.Fatal("client request survived forced shutdown")
	}
	bound, err := url.Parse(listenURL)
	require.NoError(t, err)
	conn, err := net.DialTimeout("tcp", bound.Host, time.Second)
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err)
}

// TestRunListener_Cancellation checks the long-running mode releases its
// listening socket when the command context is canceled.
func TestRunListener_Cancellation(t *testing.T) {
	// Select a spare port because RunListener accepts a specific port and
	// blocks until shutdown. Release it before starting the proxy.
	spare, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := spare.Addr().(*net.TCPAddr).Port
	addr := spare.Addr().String()
	require.NoError(t, spare.Close())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		options := Options{Authorize: stubAuthorizer("t")}
		done <- options.RunListener(ctx, "127.0.0.1", port)
	}()

	// Wait for the listener to accept a connection before canceling.
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if conn != nil {
			_ = conn.Close()
		}
		return err == nil
	}, 3*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("listener survived context cancellation")
	}
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err)
}
