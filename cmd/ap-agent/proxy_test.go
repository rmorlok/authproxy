package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAgentProxyPreflight verifies that help and invalid listener settings
// are handled before loading the host's credentials.
func TestAgentProxyPreflight(t *testing.T) {
	var out, diagnostics bytes.Buffer
	var lookups int
	getenv := func(string) string {
		lookups++
		return ""
	}
	require.Zero(t, run(t.Context(), []string{"proxy", "--help"}, getenv, &out, &diagnostics))
	for _, flag := range []string{"--connection", "--upstream-base", "--port", "--ip", "curl", "wget"} {
		require.Contains(t, out.String(), flag)
	}
	require.Empty(t, diagnostics.String())
	require.Zero(t, lookups)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing connection", nil},
		{"wrong resource kind", []string{"--connection", testToolID}},
		{"connection path traversal", []string{"--connection", testConnectionID + "/../" + testToolID}},
		{"connection path separator", []string{"--connection", testConnectionID + `\anything`}},
		{"wrong upstream scheme", []string{"--connection", testConnectionID, "--upstream-base", "ftp://private-target.example.test/"}},
		{"missing upstream host", []string{"--connection", testConnectionID, "--upstream-base", "https:/private-target"}},
		{"malformed upstream URL", []string{"--connection", testConnectionID, "--upstream-base", "https://private-target%"}},
		{"invalid IP", []string{"--connection", testConnectionID, "--ip", "private-target"}},
		{"zero port", []string{"--connection", testConnectionID, "--port", "0"}},
		{"negative port", []string{"--connection", testConnectionID, "--port", "-1"}},
		{"port out of range", []string{"--connection", testConnectionID, "--port", "65536"}},
		{"unknown child", []string{"--connection", testConnectionID, "private-target"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out.Reset()
			diagnostics.Reset()
			args := append([]string{"proxy"}, tc.args...)
			require.Equal(t, exitUsage, run(t.Context(), args, getenv, &out, &diagnostics))
			require.Empty(t, out.String())
			var got failure
			require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &got))
			require.Equal(t, "local_error", got.Code)
			require.NotContains(t, got.Message, "AUTHPROXY_URL")
			require.NotContains(t, got.Message, "private-target")
			require.Zero(t, lookups)
		})
	}
}

// TestAgentProxyInvalidCredentials checks that a malformed endpoint and a
// missing token file fail locally without exposing either supplied value.
func TestAgentProxyInvalidCredentials(t *testing.T) {
	for _, env := range []map[string]string{
		{"AUTHPROXY_URL": "https://private-endpoint:private-password@example.test", "AUTHPROXY_TOKEN": testBearer},
		{"AUTHPROXY_URL": "https://example.test", "AUTHPROXY_TOKEN_FILE": filepath.Join(t.TempDir(), "private-token-path"), "AUTHPROXY_TOKEN": testBearer},
	} {
		var out, diagnostics bytes.Buffer
		getenv := func(key string) string { return env[key] }
		require.Equal(t, exitUsage, run(t.Context(), []string{"proxy", "--connection", testConnectionID}, getenv, &out, &diagnostics))
		require.Empty(t, out.String())
		var got failure
		require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &got))
		require.Equal(t, "local_error", got.Code)
		for _, private := range []string{"private-endpoint", "private-password", "private-token-path", testBearer} {
			require.NotContains(t, diagnostics.String(), private)
		}
	}
}

// TestAgentProxyMissingURL verifies the shared runner rejects incomplete child
// arguments without making an API request.
func TestAgentProxyMissingURL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the substitute executable uses /bin/sh")
	}
	binDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "curl"), []byte("#!/bin/sh\nexit 90\n"), 0700))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	var out, diagnostics bytes.Buffer
	require.Equal(t, exitUsage, run(t.Context(), []string{"proxy", "--connection", testConnectionID, "curl", "-X", "POST"}, discoveryEnv(server.URL), &out, &diagnostics))
	require.Empty(t, out.String())
	var got failure
	require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &got))
	require.Equal(t, "local_error", got.Code)
	require.Contains(t, got.Message, "could not find an http(s) URL")
	require.Zero(t, calls.Load())
}

// agentProxyListener owns a running CLI command and its local address.
// Captured streams and the exit code are safe to inspect once done closes.
type agentProxyListener struct {
	address     string
	cancel      context.CancelFunc
	done        chan struct{}
	stdout      bytes.Buffer
	diagnostics bytes.Buffer
	exitCode    int
}

// startAgentProxyListener runs the command on a loopback port and waits for
// readiness using a TCP connection, which itself sends no HTTP request.
func startAgentProxyListener(t *testing.T, getenv func(string) string, connectionID string, flags ...string) *agentProxyListener {
	t.Helper()
	spare, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := spare.Addr().(*net.TCPAddr).Port
	address := spare.Addr().String()
	require.NoError(t, spare.Close())

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	listener := &agentProxyListener{address: address, cancel: cancel, done: make(chan struct{})}
	args := []string{"proxy", "--connection", connectionID, "--port", strconv.Itoa(port)}
	args = append(args, flags...)
	go func() {
		listener.exitCode = runWithInput(ctx, args, getenv, strings.NewReader(""), &listener.stdout, &listener.diagnostics)
		close(listener.done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-listener.done:
		case <-time.After(5 * time.Second):
			t.Error("proxy listener did not exit during cleanup")
		}
	})
	deadline := time.After(5 * time.Second)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-listener.done:
			t.Fatalf("proxy exited before listening: %d: %s", listener.exitCode, listener.diagnostics.String())
		case <-deadline:
			t.Fatal("proxy did not start listening")
		case <-poll.C:
			conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				return listener
			}
		}
	}
}

// stop verifies intentional cancellation releases the socket and leaves the
// listener's streams free of startup logs or diagnostics.
func (l *agentProxyListener) stop(t *testing.T) {
	t.Helper()
	l.cancel()
	select {
	case <-l.done:
	case <-time.After(5 * time.Second):
		t.Fatal("proxy did not exit on cancellation")
	}
	require.Zero(t, l.exitCode, l.diagnostics.String())
	require.Empty(t, l.stdout.String())
	require.Empty(t, l.diagnostics.String())
	conn, err := net.DialTimeout("tcp", l.address, time.Second)
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err, "listener still accepts connections")
}

// TestAgentProxyListener exercises the long-running signed relay with scoped
// tokens, including streaming output, file-token rotation and API refusal.
func TestAgentProxyListener(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	defer close(release)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/mounted/api/v1/connections/"+testConnectionID+"/_proxyRaw", r.URL.Path)
		assert.Empty(t, r.URL.RawQuery)
		switch calls.Add(1) {
		case 1:
			assert.Equal(t, "Bearer proxy-file-token", r.Header.Get("Authorization"))
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "https://upstream.example.test/root/events?q=one", r.Header.Get("X-AuthProxy-Upstream-URL"))
			assert.Equal(t, []string{"team=calendar", "kind=events"}, r.Header.Values("X-AuthProxy-Label"))
			assert.Equal(t, "custom-header", r.Header.Get("X-Custom"))
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, "caller body", string(body))
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Provider-Header", "provider-value")
			_, _ = io.WriteString(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			// The caller must see the first event while this request is still
			// open. Its eventual cancellation also stops the upstream stream.
			select {
			case <-release:
			case <-r.Context().Done():
			}
		case 2:
			assert.Equal(t, "Bearer tool-only-file-token", r.Header.Get("Authorization"))
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "https://other.example.test/request", r.Header.Get("X-AuthProxy-Upstream-URL"))
			w.Header().Set("X-AuthProxy-Send-Evidence", "notSent")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "proxy permission denied")
		default:
			t.Error("unexpected extra proxy request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(server.Close)
	tokenPath := filepath.Join(t.TempDir(), "private-token")
	require.NoError(t, os.WriteFile(tokenPath, []byte(" proxy-file-token\n"), 0600))
	env := map[string]string{
		"AUTHPROXY_URL":        server.URL + "/mounted/",
		"AUTHPROXY_TOKEN":      testBearer,
		"AUTHPROXY_TOKEN_FILE": tokenPath,
	}
	getenv := func(key string) string { return env[key] }
	client := &http.Client{Timeout: 5 * time.Second}

	listener := startAgentProxyListener(t, getenv, testConnectionID, "--upstream-base", "https://upstream.example.test/root/")
	require.Zero(t, calls.Load(), "proxy must not make a discovery or authorization pre-read")
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+listener.address+"/events?q=one", strings.NewReader("caller body"))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer caller-token")
	request.Header.Add("X-AuthProxy-Label", "team=calendar")
	request.Header.Add("X-AuthProxy-Label", "kind=events")
	request.Header.Set("X-Custom", "custom-header")
	response, err := client.Do(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "text/event-stream", response.Header.Get("Content-Type"))
	require.Equal(t, "provider-value", response.Header.Get("X-Provider-Header"))
	reader := bufio.NewReader(response.Body)
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "data: first\n", line)
	require.NoError(t, response.Body.Close())
	listener.stop(t)
	require.EqualValues(t, 1, calls.Load())

	// Rotate the host-managed file for the next command. The server's 403
	// must pass through the listener even when the caller sets Authorization.
	require.NoError(t, os.WriteFile(tokenPath, []byte("tool-only-file-token\n"), 0600))
	listener = startAgentProxyListener(t, getenv, testConnectionID)
	require.EqualValues(t, 1, calls.Load())
	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+listener.address+"/ignored", nil)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer wider-caller-token")
	request.Header.Set("X-AuthProxy-Upstream-URL", "https://other.example.test/request")
	response, err = client.Do(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	require.Equal(t, "notSent", response.Header.Get("X-AuthProxy-Send-Evidence"))
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, "proxy permission denied", string(body))
	listener.stop(t)
	require.EqualValues(t, 2, calls.Load(), "denied requests must not be retried")
}

// TestAgentProxyListenerTokenRotation verifies that a running listener uses
// the current file contents per request, rejects unreadable or invalid files
// locally, and resumes forwarding when the host restores a valid token.
func TestAgentProxyListenerTokenRotation(t *testing.T) {
	var calls atomic.Int32
	upstreamTokens := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		upstreamTokens <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	tokenPath := filepath.Join(t.TempDir(), "private-token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("one\n"), 0600))
	env := map[string]string{
		"AUTHPROXY_URL":        server.URL,
		"AUTHPROXY_TOKEN":      testBearer,
		"AUTHPROXY_TOKEN_FILE": tokenPath,
	}
	getenv := func(key string) string { return env[key] }
	listener := startAgentProxyListener(t, getenv, testConnectionID, "--upstream-base", "https://upstream.example.test")
	client := &http.Client{Timeout: 5 * time.Second}

	// The caller's Authorization header must never replace the host token.
	// A local credential error must not send any request to AuthProxy.
	request := func(wantToken string, wantStatus int, wantCalls int32) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+listener.address+"/items", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer private-caller-token")
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, wantStatus, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NotContains(t, string(body), testBearer)
		require.NotContains(t, string(body), tokenPath)
		require.NotContains(t, string(body), "private-invalid-token")
		require.NotContains(t, string(body), "private-caller-token")
		require.Equal(t, wantCalls, calls.Load())
		if wantToken != "" {
			select {
			case got := <-upstreamTokens:
				require.Equal(t, "Bearer "+wantToken, got)
			default:
				t.Fatal("expected an authenticated request")
			}
		}
	}

	// Both successful requests use the same listener, with the second
	// observing a replacement token file without restarting the command.
	request("one", http.StatusOK, 1)
	replacementPath := tokenPath + ".replacement"
	require.NoError(t, os.WriteFile(replacementPath, []byte("two\n"), 0600))
	require.NoError(t, os.Rename(replacementPath, tokenPath))
	request("two", http.StatusOK, 2)

	// During failed rotations the relay refuses the request before sending,
	// without falling back to the environment or the caller's bearer token.
	require.NoError(t, os.WriteFile(tokenPath, []byte("private-invalid-token\r\nInjected: value"), 0600))
	request("", http.StatusServiceUnavailable, 2)
	require.NoError(t, os.Remove(tokenPath))
	request("", http.StatusServiceUnavailable, 2)

	// Restoring valid credentials recovers the listener without a restart.
	require.NoError(t, os.WriteFile(tokenPath, []byte("three\n"), 0600))
	request("three", http.StatusOK, 3)
	listener.stop(t)
}

// TestAgentProxyConnectionIDPath verifies that delimiters within a prefixed ID
// cannot alter the AuthProxy request route or introduce a query or fragment.
func TestAgentProxyConnectionIDPath(t *testing.T) {
	const id = "cxn_example?extra=parameter#fragment%2F"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/api/v1/connections/"+url.PathEscape(id)+"/_proxyRaw", r.URL.EscapedPath())
		assert.Equal(t, "/api/v1/connections/"+id+"/_proxyRaw", r.URL.Path)
		assert.Empty(t, r.URL.RawQuery)
		assert.Equal(t, "Bearer "+testBearer, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	listener := startAgentProxyListener(t, discoveryEnv(server.URL), id, "--upstream-base", "https://example.test")
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Get("http://" + listener.address + "/resource")
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	require.NoError(t, response.Body.Close())
	listener.stop(t)
	require.EqualValues(t, 1, calls.Load())
}

const agentProxyChildEnv = "AUTHPROXY_TEST_AGENT_PROXY_CHILD"

// TestAgentProxyChild represents curl/wget in a separate process. It sends
// stdin to the rewritten loopback URL and copies the complete response to
// stdout, while stderr records its argv for the parent to inspect.
func TestAgentProxyChild(t *testing.T) {
	if os.Getenv(agentProxyChildEnv) != "1" {
		return
	}
	for _, secret := range []string{"AUTHPROXY_TOKEN", "AUTHPROXY_TOKEN_FILE"} {
		if _, present := os.LookupEnv(secret); present {
			fmt.Fprintln(os.Stderr, "child inherited a host credential variable")
			os.Exit(90)
		}
	}
	separator := slices.Index(os.Args, "--")
	if separator < 0 {
		os.Exit(91)
	}
	args := os.Args[separator+1:]
	if err := json.NewEncoder(os.Stderr).Encode(args); err != nil {
		os.Exit(91)
	}
	// This helper accepts just the loopback URL forms used in the test; URL
	// discovery and rewriting are handled by the real CLI command.
	var target string
	for _, arg := range args {
		if value := strings.TrimPrefix(arg, "--url="); strings.HasPrefix(value, "http://127.0.0.1:") {
			target = value
			break
		}
	}
	if target == "" {
		os.Exit(91)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, os.Stdin)
	if err != nil {
		os.Exit(92)
	}
	request.Header.Set("Authorization", "Bearer child-supplied-token")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		os.Exit(92)
	}
	_, err = io.Copy(os.Stdout, response.Body)
	response.Body.Close()
	if err != nil {
		os.Exit(92)
	}
	if response.StatusCode == http.StatusForbidden {
		// Use the selected tool's HTTP error exit code to exercise propagation.
		code, err := strconv.Atoi(os.Getenv("AUTHPROXY_TEST_AGENT_PROXY_DENIED_EXIT"))
		if err != nil || code == 0 {
			os.Exit(93)
		}
		os.Exit(code)
	}
	if response.StatusCode != http.StatusOK {
		os.Exit(93)
	}
	os.Exit(0)
}

// TestAgentProxyOneShot uses substitute curl and wget executables to exercise
// the CLI's child invocation, credential isolation and exit status handling.
func TestAgentProxyOneShot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the substitute executable uses /bin/sh")
	}
	binDir := t.TempDir()
	executable, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("AUTHPROXY_TEST_AGENT_PROXY_BINARY", executable)
	t.Setenv(agentProxyChildEnv, "1")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// These values are inherited by ap-agent itself but must be removed when
	// it starts the child. The test child fails if either variable is present.
	tokenPath := filepath.Join(t.TempDir(), "private-token-file")
	require.NoError(t, os.WriteFile(tokenPath, []byte(" child-file-token\n"), 0600))
	t.Setenv("AUTHPROXY_TOKEN", testBearer)
	t.Setenv("AUTHPROXY_TOKEN_FILE", tokenPath)
	const wrapper = `#!/bin/sh
exec "$AUTHPROXY_TEST_AGENT_PROXY_BINARY" -test.run '^TestAgentProxyChild$' -- "$@"
`
	for _, tool := range []string{"curl", "wget"} {
		require.NoError(t, os.WriteFile(filepath.Join(binDir, tool), []byte(wrapper), 0700))
	}

	for _, tc := range []struct {
		name, tool, upstreamBase, upstream, token string
		args                                      []string
		urlIndex, status, exitCode                int
	}{
		{"curl derives base", "curl", "", "https://api.example.test/events?q=one", "child-file-token", []string{"-X", "POST", "--url=https://api.example.test/events?q=one", "-d", "@-"}, 2, http.StatusOK, 0},
		{"wget forwards denied response", "wget", "https://other.example.test/root/", "https://other.example.test/root/events?q=one", "tool-only-file-token", []string{"-O", "-", "https://api.example.test/events?q=one", "--user-agent", "test agent"}, 2, http.StatusForbidden, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(tokenPath, []byte(tc.token+"\n"), 0600))
			t.Setenv("AUTHPROXY_TEST_AGENT_PROXY_DENIED_EXIT", strconv.Itoa(tc.exitCode))
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/connections/"+testConnectionID+"/_proxyRaw", r.URL.Path)
				assert.Equal(t, "Bearer "+tc.token, r.Header.Get("Authorization"))
				assert.Equal(t, tc.upstream, r.Header.Get("X-AuthProxy-Upstream-URL"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, "stdin from parent", string(body))
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "body from AuthProxy")
			}))
			defer server.Close()
			t.Setenv("AUTHPROXY_URL", server.URL)
			args := []string{"proxy", "--connection", testConnectionID}
			if tc.upstreamBase != "" {
				args = append(args, "--upstream-base", tc.upstreamBase)
			}
			args = append(append(args, tc.tool), tc.args...)
			var out, diagnostics bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			require.Equal(t, tc.exitCode, runWithInput(ctx, args, os.Getenv, strings.NewReader("stdin from parent"), &out, &diagnostics), diagnostics.String())
			require.EqualValues(t, 1, calls.Load())
			require.Equal(t, "body from AuthProxy", out.String())

			// The child sees the rewritten URL and its original remaining
			// arguments, and only the child's stderr reaches the caller.
			var actual []string
			require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &actual), diagnostics.String())
			require.Len(t, actual, len(tc.args))
			local, err := url.Parse(strings.TrimPrefix(actual[tc.urlIndex], "--url="))
			require.NoError(t, err)
			require.Equal(t, "http", local.Scheme)
			require.Equal(t, "127.0.0.1", local.Hostname())
			require.Equal(t, "/events", local.Path)
			require.Equal(t, "q=one", local.RawQuery)
			require.Equal(t, strings.HasPrefix(tc.args[tc.urlIndex], "--url="), strings.HasPrefix(actual[tc.urlIndex], "--url="))
			actual[tc.urlIndex] = tc.args[tc.urlIndex]
			require.Equal(t, tc.args, actual)
			require.NotContains(t, diagnostics.String(), testBearer)
			require.NotContains(t, diagnostics.String(), tokenPath)

			// Exiting the one-shot child must release its ephemeral listener.
			conn, err := net.DialTimeout("tcp", local.Host, time.Second)
			if conn != nil {
				_ = conn.Close()
			}
			require.Error(t, err, "one-shot listener still accepts connections")
		})
	}
}
