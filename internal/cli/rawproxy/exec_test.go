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

// TestRunExecChild is the test subprocess used in place of curl or wget. It
// echoes argv to stderr, POSTs its stdin through the rewritten URL, and copies
// the response to stdout before returning the configured child exit status.
func TestRunExecChild(t *testing.T) {
	if os.Getenv("AUTHPROXY_TEST_RAWPROXY_CHILD") != "1" {
		return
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
// child exit must preserve streams and arguments and close the listener.
func TestRunExec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test subprocess wrapper uses /bin/sh")
	}
	binDir := t.TempDir()
	testExecutable, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("AUTHPROXY_TEST_RAWPROXY_BINARY", testExecutable)
	t.Setenv("AUTHPROXY_TEST_RAWPROXY_CHILD", "1")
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
	}{
		{
			name: "derived base, attached URL", tool: "curl",
			args:     []string{"-X", "POST", "--url=https://api.example.com/v1/events?q=one", "-d", "@-"},
			upstream: "https://api.example.com/v1/events?q=one",
		},
		{
			name: "explicit base, positional URL, nonzero exit", tool: "wget",
			base: "https://other.example.com/api/", exitCode: 17,
			args:     []string{"-O", "-", "https://api.example.com/v1/events?q=one", "--user-agent", "ap proxy"},
			upstream: "https://other.example.com/api/v1/events?q=one",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AUTHPROXY_TEST_RAWPROXY_EXIT_CODE", strconv.Itoa(tc.exitCode))
			// Verify the child's HTTP request enters the real raw relay and
			// arrives at AuthProxy with the chosen destination and credentials.
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/connections/cxn_test/_proxyRaw", r.URL.Path)
				assert.Equal(t, tc.upstream, r.Header.Get("X-AuthProxy-Upstream-URL"))
				assert.Equal(t, "Bearer fixed-token", r.Header.Get("Authorization"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, "body from stdin", string(body))
				_, _ = io.WriteString(w, "response from server")
			}))
			defer server.Close()

			options := Options{
				APIURL:       server.URL,
				ConnectionID: "cxn_test",
				Authorize:    func(req *http.Request) { req.Header.Set("Authorization", "Bearer fixed-token") },
			}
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
			require.Equal(t, int32(1), calls.Load())
			require.Equal(t, "response from server", stdout.String())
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

// TestRunExecUnsupportedTool ensures the shared entrypoint does not launch
// an executable other than curl or wget.
func TestRunExecUnsupportedTool(t *testing.T) {
	err := (Options{}).RunExec(t.Context(), "other-tool", nil, nil, nil, nil)
	require.ErrorContains(t, err, "only `curl <args>` or `wget <args>` are supported")
}
