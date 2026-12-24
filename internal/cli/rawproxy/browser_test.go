package rawproxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoopbackListenersRestrictBrowserRequests verifies both listener modes
// reject cross-origin browser requests identified by fetch metadata. Only the
// long-running mode also restricts Host and Origin without fetch metadata.
func TestLoopbackListenersRestrictBrowserRequests(t *testing.T) {
	for _, start := range []struct {
		name    string
		fn      func(*testing.T, Options) string
		oneShot bool
	}{
		{"one-shot", startTestListener, true},
		{"long-running", runTestListener, false},
	} {
		t.Run(start.name, func(t *testing.T) {
			var requests atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				assert.Equal(t, "Bearer test-token", req.Header.Get("Authorization"))
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer api.Close()
			base, err := url.Parse("https://upstream.example.com")
			require.NoError(t, err)
			listenURL := start.fn(t, Options{
				APIURL:       api.URL,
				ConnectionID: "cxn_test",
				UpstreamBase: base,
				Authorize:    stubAuthorizer("test-token"),
			})
			client := &http.Client{Timeout: 3 * time.Second}
			for _, tc := range []struct {
				name         string
				host         string
				origin       []string
				site         []string
				post         bool
				allow        bool
				allowOneShot bool
			}{
				{name: "command-line client", allow: true},
				{name: "loopback IPv4", host: "127.0.0.2:1234", allow: true},
				{name: "localhost without port", host: "localhost", origin: []string{"http://LOCALHOST:80"}, allow: true},
				{name: "localhost trailing dot", host: "localhost.:8080", origin: []string{"http://LOCALHOST.:8080"}, allow: true},
				{name: "same origin on bound address", origin: []string{listenURL}, site: []string{"same-origin"}, allow: true},
				{name: "browser navigation from address bar", site: []string{"none"}, allow: true},
				{name: "IPv6 same origin", host: "[::1]:8010", origin: []string{"http://[0:0:0:0:0:0:0:1]:8010"}, allow: true},
				{name: "IPv6 no port", host: "[::1]", allow: true},
				{name: "non-loopback hostname without metadata", host: "evil.example.com:8010", origin: []string{"http://evil.example.com:8010"}, allowOneShot: true},
				{name: "non-loopback IP", host: "192.0.2.1:8010", allowOneShot: true},
				{name: "invalid port", host: "localhost:65536", allowOneShot: true},
				{name: "invalid IPv6 authority", host: "::1", allowOneShot: true},
				{name: "foreign origin simple POST without metadata", origin: []string{"https://evil.example.com"}, post: true, allowOneShot: true},
				{name: "different local origin", host: "localhost:8010", origin: []string{"http://localhost:8011"}, allowOneShot: true},
				{name: "different local hostname", host: "localhost:8010", origin: []string{"http://127.0.0.1:8010"}, allowOneShot: true},
				{name: "different scheme", host: "localhost:8010", origin: []string{"https://localhost:8010"}, allowOneShot: true},
				{name: "null origin", origin: []string{"null"}, allowOneShot: true},
				{name: "empty origin", origin: []string{""}, allowOneShot: true},
				{name: "duplicate origins", origin: []string{listenURL, listenURL}, allowOneShot: true},
				{name: "combined origins", origin: []string{listenURL + " " + listenURL}, allowOneShot: true},
				{name: "origin with path", origin: []string{listenURL + "/path"}, allowOneShot: true},
				{name: "origin with query", origin: []string{listenURL + "?q=1"}, allowOneShot: true},
				{name: "origin with fragment", origin: []string{listenURL + "#"}, allowOneShot: true},
				{name: "origin with userinfo", origin: []string{"http://user@localhost:8010"}, host: "localhost:8010", allowOneShot: true},
				{name: "DNS rebinding with same-origin metadata", host: "evil.example.com:8010", origin: []string{"http://evil.example.com:8010"}, site: []string{"same-origin"}},
				{name: "foreign origin simple POST with metadata", origin: []string{"https://evil.example.com"}, post: true, site: []string{"cross-site"}},
				{name: "foreign origin with same-origin metadata", origin: []string{"https://evil.example.com"}, site: []string{"same-origin"}},
				{name: "cross site browser with no Origin", site: []string{"cross-site"}},
				{name: "same site browser with no Origin", site: []string{"same-site"}},
				{name: "multiple fetch sites", site: []string{"same-origin", "cross-site"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					// Exercise the actual listener with browser-like headers
					// and count whether a request reaches AuthProxy.
					before := requests.Load()
					method := http.MethodGet
					var body io.Reader
					if tc.post {
						method = http.MethodPost
						body = strings.NewReader("request body")
					}
					req, err := http.NewRequestWithContext(t.Context(), method, listenURL+"/read", body)
					require.NoError(t, err)
					if tc.post {
						req.Header.Set("Content-Type", "text/plain")
					}
					if tc.host != "" {
						req.Host = tc.host
					}
					if tc.origin != nil {
						req.Header["Origin"] = tc.origin
					}
					if tc.site != nil {
						req.Header["Sec-Fetch-Site"] = tc.site
					}
					resp, err := client.Do(req)
					require.NoError(t, err)
					defer resp.Body.Close()
					_, err = io.Copy(io.Discard, resp.Body)
					require.NoError(t, err)
					if tc.allow || (start.oneShot && tc.allowOneShot) {
						assert.Equal(t, http.StatusNoContent, resp.StatusCode)
						assert.Equal(t, before+1, requests.Load())
					} else {
						assert.Equal(t, http.StatusForbidden, resp.StatusCode)
						assert.Equal(t, before, requests.Load())
					}
				})
			}
		})
	}
}

// TestNonLoopbackListenerAllowsRemoteOrigins preserves explicitly opted-in
// non-loopback proxy behavior, even when a caller connects via loopback.
func TestNonLoopbackListenerAllowsRemoteOrigins(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, "Bearer test-token", req.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer api.Close()
	options := Options{
		APIURL:       api.URL,
		ConnectionID: "cxn_test",
		Authorize:    stubAuthorizer("test-token"),
	}

	// Bind to all interfaces but connect using the loopback interface.
	listenURL, shutdown, err := options.StartListener("0.0.0.0:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		assert.NoError(t, shutdown(ctx))
	})
	bound, err := url.Parse(listenURL)
	require.NoError(t, err)
	loopbackURL := "http://" + net.JoinHostPort("127.0.0.1", bound.Port())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, loopbackURL+"/read", nil)
	require.NoError(t, err)
	req.Host = "remote.example.com"
	req.Header.Set("Origin", "https://another.example.com")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set(rawProxyEnvelopeHeader, "https://upstream.example.com/read")
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
}

// startTestListener starts the one-shot listener on a real ephemeral port.
func startTestListener(t *testing.T, options Options) string {
	t.Helper()
	listenURL, shutdown, err := options.StartListener("127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		assert.NoError(t, shutdown(ctx))
	})
	return listenURL
}

// runTestListener reserves a port for RunListener and waits until the server
// accepts connections. Cleanup cancels the long-running command.
func runTestListener(t *testing.T, options Options) string {
	t.Helper()
	spare, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := spare.Addr().(*net.TCPAddr).Port
	require.NoError(t, spare.Close())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- options.RunListener(ctx, "127.0.0.1", port)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.Canceled)
		case <-time.After(3 * time.Second):
			t.Error("listener survived cancellation")
		}
	})
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if conn != nil {
			_ = conn.Close()
		}
		return err == nil
	}, 3*time.Second, 10*time.Millisecond)
	return "http://" + addr
}
