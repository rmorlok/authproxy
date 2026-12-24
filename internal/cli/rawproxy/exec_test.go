package rawproxy

import (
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
	"os/exec"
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

// TestFindURLArg covers the supported argv forms and rejects values that
// do not parse as HTTP(S) URLs.
func TestFindURLArg(t *testing.T) {
	t.Run("positional URL", func(t *testing.T) {
		idx, u, err := findURLArg([]string{"-X", "POST", "https://api.example.com/x", "-d", "{}"})
		require.NoError(t, err)
		assert.Equal(t, 2, idx)
		assert.Equal(t, "https://api.example.com/x", u.String())
	})
	t.Run("--url separated value", func(t *testing.T) {
		idx, u, err := findURLArg([]string{"--url", "https://api.example.com/y"})
		require.NoError(t, err)
		assert.Equal(t, 1, idx)
		assert.Equal(t, "https://api.example.com/y", u.String())
	})
	t.Run("--url=value attached", func(t *testing.T) {
		idx, u, err := findURLArg([]string{"-X", "GET", "--url=https://api.example.com/z"})
		require.NoError(t, err)
		assert.Equal(t, 2, idx)
		assert.Equal(t, "https://api.example.com/z", u.String())
	})
	t.Run("missing URL", func(t *testing.T) {
		_, _, err := findURLArg([]string{"-X", "POST", "-d", "@body"})
		require.Error(t, err)
	})
	t.Run("relative path is not a URL", func(t *testing.T) {
		_, _, err := findURLArg([]string{"/just/a/path"})
		require.Error(t, err)
	})
	t.Run("file URL is not picked up", func(t *testing.T) {
		_, _, err := findURLArg([]string{"file:///etc/hosts"})
		require.Error(t, err)
	})
}

// TestWithLoopbackNoProxy verifies that both proxy exemption variables cover
// the local listener while retaining exemptions for unrelated destinations.
func TestWithLoopbackNoProxy(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		input      []string
		want       string
	}{
		{
			name: "no existing exemptions", tool: "curl",
			want: "127.0.0.1",
		},
		{
			name: "preserve union and remove duplicates", tool: "wget",
			input: []string{"no_proxy=example.com, 127.0.0.1", "NO_PROXY=example.org,example.com"},
			want:  "example.com,127.0.0.1,example.org",
		},
		{
			name: "uppercase only", tool: "curl",
			input: []string{"NO_PROXY=.example.com"},
			want:  ".example.com,127.0.0.1",
		},
		{
			name: "empty variables", tool: "wget",
			input: []string{"no_proxy=", "NO_PROXY="},
			want:  "127.0.0.1",
		},
		{
			name: "curl wildcard", tool: "curl",
			input: []string{"NO_PROXY=*", "no_proxy=.example.com"},
			want:  "*",
		},
		{
			name: "wget wildcard", tool: "wget",
			input: []string{"no_proxy=*"},
			want:  "*,127.0.0.1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Keep unrelated proxy variables and the caller's environment intact.
			unrelated := []string{"http_proxy=http://proxy.example.com", "ALL_PROXY=http://proxy.example.org", "OTHER=value"}
			input := append(slices.Clone(unrelated), tc.input...)
			original := slices.Clone(input)
			got := withLoopbackNoProxy(tc.tool, input)
			require.Equal(t, append(unrelated, "no_proxy="+tc.want, "NO_PROXY="+tc.want), got)
			require.Equal(t, original, input)
		})
	}
}

// TestRunExecChild is the test subprocess used in place of curl or wget. It
// echoes argv to stderr, POSTs its stdin through the rewritten URL, and copies
// the response to stdout before returning the configured child exit status.
func TestRunExecChild(t *testing.T) {
	if os.Getenv("AUTHPROXY_TEST_RAWPROXY_CHILD") != "1" {
		return
	}
	exemptions := strings.Split(os.Getenv("no_proxy"), ",")
	expected := strings.Split(os.Getenv("AUTHPROXY_TEST_RAWPROXY_NO_PROXY"), ",")
	slices.Sort(exemptions)
	slices.Sort(expected)
	if !slices.Equal(exemptions, expected) || os.Getenv("no_proxy") != os.Getenv("NO_PROXY") {
		fmt.Fprintln(os.Stderr, "child proxy exemptions differ from expected")
		os.Exit(2)
	}
	separator := slices.Index(os.Args, "--")
	if separator < 0 {
		fmt.Fprintln(os.Stderr, "missing child arguments")
		os.Exit(2)
	}
	args := os.Args[separator+1:]
	if err := json.NewEncoder(os.Stderr).Encode(args); err != nil {
		os.Exit(2)
	}
	_, target, err := findURLArg(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	// Emulate the curl/wget header flags used in the one-shot regression cases.
	// HTTP Host is a request authority in Go and needs to be assigned separately.
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-H" && args[i] != "--header" {
			continue
		}
		key, value, ok := strings.Cut(args[i+1], ":")
		if !ok {
			fmt.Fprintln(os.Stderr, "invalid header argument")
			os.Exit(2)
		}
		if strings.EqualFold(key, "Host") {
			req.Host = strings.TrimSpace(value)
		} else {
			req.Header.Set(key, strings.TrimSpace(value))
		}
		i++
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_, err = io.Copy(os.Stdout, resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		os.Exit(2)
	}
	exitCode, err := strconv.Atoi(os.Getenv("AUTHPROXY_TEST_RAWPROXY_EXIT_CODE"))
	if err != nil {
		os.Exit(2)
	}
	os.Exit(exitCode)
}

// TestRunExec verifies the one-shot lifecycle with a fake curl or wget that
// makes a real request through the listener. Both success and a nonzero
// child exit must preserve streams and arguments and close the listener. It
// also verifies custom Origin and Host headers and cross-site request denial.
func TestRunExec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test subprocess wrapper uses /bin/sh")
	}
	binDir := t.TempDir()
	testExecutable, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("AUTHPROXY_TEST_RAWPROXY_BINARY", testExecutable)
	t.Setenv("AUTHPROXY_TEST_RAWPROXY_CHILD", "1")
	t.Setenv("no_proxy", "parent.lower.example")
	t.Setenv("NO_PROXY", "parent.upper.example")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Each fake executable invokes the same test helper and delivers the exact
	// child argv after --, without needing curl or wget installed on the host.
	const wrapper = `#!/bin/sh
exec "$AUTHPROXY_TEST_RAWPROXY_BINARY" -test.run '^TestRunExecChild$' -- "$@"
`
	for _, tool := range []string{"curl", "wget"} {
		require.NoError(t, os.WriteFile(filepath.Join(binDir, tool), []byte(wrapper), 0700))
	}

	for _, tc := range []struct {
		name, tool, base, upstream string
		args                       []string
		exitCode                   int
		customEnv                  bool
		denied                     bool
	}{
		{
			name: "derived base, attached URL", tool: "curl",
			args:     []string{"-X", "POST", "--url=https://api.example.com/v1/events?q=one", "-d", "@-", "-H", "Origin: https://app.example.com", "-H", "Host: api.example.com"},
			upstream: "https://api.example.com/v1/events?q=one",
		},
		{
			name: "explicit base, positional URL, nonzero exit", tool: "wget",
			base: "https://other.example.com/api/", exitCode: 17,
			args:      []string{"-O", "-", "https://api.example.com/v1/events?q=one", "--user-agent", "ap proxy", "--header", "Origin: https://app.example.com", "--header", "Host: api.example.com"},
			upstream:  "https://other.example.com/api/v1/events?q=one",
			customEnv: true,
		},
		{
			name: "cross-site fetch metadata is denied", tool: "curl",
			args:     []string{"https://api.example.com/v1/events?q=one", "-H", "Origin: https://app.example.com", "-H", "Host: api.example.com", "-H", "Sec-Fetch-Site: cross-site"},
			exitCode: 2,
			denied:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AUTHPROXY_TEST_RAWPROXY_EXIT_CODE", strconv.Itoa(tc.exitCode))
			t.Setenv("AUTHPROXY_TEST_RAWPROXY_NO_PROXY", "parent.lower.example,parent.upper.example,127.0.0.1")
			// Verify the child's HTTP request enters the real raw relay and
			// arrives at AuthProxy with the chosen destination and credentials.
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/connections/cxn_test/_proxyRaw", r.URL.Path)
				assert.Equal(t, tc.upstream, r.Header.Get("X-AuthProxy-Upstream-URL"))
				assert.Equal(t, "Bearer fixed-token", r.Header.Get("Authorization"))
				// Origin reaches the API, while the caller's Host still cannot
				// replace the authority of the configured AuthProxy API URL.
				assert.Equal(t, "https://app.example.com", r.Header.Get("Origin"))
				assert.Equal(t, r.Context().Value(http.LocalAddrContextKey).(net.Addr).String(), r.Host)
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, "body from stdin", string(body))
				_, _ = io.WriteString(w, "response from server")
			}))
			defer server.Close()

			options := Options{
				APIURL:       server.URL,
				ConnectionID: "cxn_test",
				Authorize: func(req *http.Request) error {
					req.Header.Set("Authorization", "Bearer fixed-token")
					return nil
				},
			}
			// An explicit child environment replaces the inherited environment.
			// Its exemptions must be used while the parent environment stays intact.
			if tc.customEnv {
				options.ChildEnv = append(os.Environ(),
					"no_proxy=child.lower.example", "NO_PROXY=child.upper.example",
					"AUTHPROXY_TEST_RAWPROXY_NO_PROXY=child.lower.example,child.upper.example,127.0.0.1")
			}
			originalEnv := slices.Clone(options.ChildEnv)
			if tc.base != "" {
				options.UpstreamBase, err = url.Parse(tc.base)
				require.NoError(t, err)
			}
			args := slices.Clone(tc.args)
			var stdout, stderr bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			err := options.RunExec(ctx, tc.tool, args, strings.NewReader("body from stdin"), &stdout, &stderr)
			if tc.exitCode == 0 {
				require.NoError(t, err)
			} else {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				require.Equal(t, tc.exitCode, exitErr.ExitCode())
			}
			if tc.denied {
				require.Zero(t, calls.Load())
				require.Contains(t, stdout.String(), "disallowed loopback request")
			} else {
				require.Equal(t, int32(1), calls.Load())
				require.Equal(t, "response from server", stdout.String())
			}
			require.Equal(t, originalEnv, options.ChildEnv)
			require.Equal(t, "parent.lower.example", os.Getenv("no_proxy"))
			require.Equal(t, "parent.upper.example", os.Getenv("NO_PROXY"))
			// Only the selected URL is rewritten, including retaining an
			// attached --url= prefix. Caller-owned argv stays unchanged.
			var actual []string
			require.NoError(t, json.Unmarshal(stderr.Bytes(), &actual), stderr.String())
			idx, local, err := findURLArg(actual)
			require.NoError(t, err)
			origIdx, original, err := findURLArg(tc.args)
			require.NoError(t, err)
			require.Equal(t, origIdx, idx)
			require.Equal(t, "http", local.Scheme)
			require.Equal(t, "127.0.0.1", local.Hostname())
			require.Equal(t, original.Path, local.Path)
			require.Equal(t, original.RawQuery, local.RawQuery)
			require.Equal(t, strings.HasPrefix(tc.args[idx], "--url="), strings.HasPrefix(actual[idx], "--url="))
			actual[idx] = tc.args[idx]
			require.Equal(t, tc.args, actual)
			require.Equal(t, tc.args, args)

			// RunExec owns the ephemeral listener and shuts it down before
			// returning, even when the child exits with a failure status.
			conn, err := net.DialTimeout("tcp", local.Host, time.Second)
			if conn != nil {
				conn.Close()
			}
			require.Error(t, err, "one-shot listener still accepts connections")
		})
	}
}

// TestRunExecBypassesExternalProxy exercises installed curl and wget binaries
// when the user's environment configures an HTTP proxy and the caller supplies
// an Origin and Host header for an upstream request.
func TestRunExecBypassesExternalProxy(t *testing.T) {
	for _, tc := range []struct {
		tool string
		args []string
	}{
		{"curl", []string{"-q", "-fsS", "--max-time", "5", "--data", "request body", "-H", "Origin: https://app.example.com", "-H", "Host: api.example.com"}},
		{"wget", []string{"--no-config", "-q", "-O", "-", "--timeout=5", "--tries=1", "--post-data=request body", "--header=Origin: https://app.example.com", "--header=Host: api.example.com"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			if _, err := exec.LookPath(tc.tool); err != nil {
				t.Skipf("%s is not installed", tc.tool)
			}

			// A local stand-in for an external proxy detects any child request
			// which incorrectly follows the inherited proxy configuration.
			var proxyCalls atomic.Int32
			externalProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proxyCalls.Add(1)
				_, _ = io.WriteString(w, "unexpected proxy response")
			}))
			defer externalProxy.Close()
			for _, key := range []string{"http_proxy", "HTTP_PROXY", "all_proxy", "ALL_PROXY"} {
				t.Setenv(key, externalProxy.URL)
			}
			t.Setenv("no_proxy", "lower.example")
			t.Setenv("NO_PROXY", "upper.example")

			// The request should reach AuthProxy through the ephemeral listener.
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "https://api.example.com/v1/events?q=1", r.Header.Get("X-AuthProxy-Upstream-URL"))
				assert.Equal(t, "Bearer fixed-token", r.Header.Get("Authorization"))
				assert.Equal(t, "https://app.example.com", r.Header.Get("Origin"))
				assert.Equal(t, r.Context().Value(http.LocalAddrContextKey).(net.Addr).String(), r.Host)
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, "request body", string(body))
				_, _ = io.WriteString(w, "response from server")
			}))
			defer server.Close()

			options := Options{
				APIURL: server.URL, ConnectionID: "cxn_test",
				Authorize: func(req *http.Request) error {
					req.Header.Set("Authorization", "Bearer fixed-token")
					return nil
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			args := append(slices.Clone(tc.args), "https://api.example.com/v1/events?q=1")
			var stdout, stderr bytes.Buffer
			require.NoError(t, options.RunExec(ctx, tc.tool, args, nil, &stdout, &stderr), stderr.String())
			require.Equal(t, "response from server", stdout.String())
			require.Equal(t, int32(1), calls.Load())
			require.Zero(t, proxyCalls.Load())
		})
	}
}

// TestRunExecUnsupportedTool ensures the shared entrypoint does not launch
// an executable other than curl or wget.
func TestRunExecUnsupportedTool(t *testing.T) {
	err := (Options{}).RunExec(t.Context(), "other-tool", nil, nil, nil, nil)
	require.ErrorContains(t, err, "only `curl <args>` or `wget <args>` are supported")
}
