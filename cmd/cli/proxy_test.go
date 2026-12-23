package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProxyCmd_InterspersedFalse_PreservesCurlArgs proves that cobra's
// SetInterspersed(false) keeps curl's own flags out of cobra's flag
// parser, so `ap proxy --connection cxn_x curl -X POST https://...`
// lands `["curl", "-X", "POST", "https://..."]` in RunE without
// cobra trying to claim -X.
func TestProxyCmd_InterspersedFalse_PreservesCurlArgs(t *testing.T) {
	var ran []string
	cmd := cmdProxy()
	// Swap in a RunE that just captures args so we don't try to
	// resolve a real signer or open a socket.
	cmd.RunE = func(c *cobra.Command, args []string) error { ran = args; return nil }

	cmd.SetArgs([]string{"--connection", "cxn_x", "curl", "-X", "POST", "https://api.example.com/v1/x", "--data", "@body.json"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, []string{"curl", "-X", "POST", "https://api.example.com/v1/x", "--data", "@body.json"}, ran)
}

// Same boundary check, but with the `wget` discriminator. wget's flag
// surface is smaller than curl's but still has things like -O, -q, and
// --user-agent that must reach RunE intact.
func TestProxyCmd_InterspersedFalse_PreservesWgetArgs(t *testing.T) {
	var ran []string
	cmd := cmdProxy()
	cmd.RunE = func(c *cobra.Command, args []string) error { ran = args; return nil }

	cmd.SetArgs([]string{"--connection", "cxn_x", "wget", "-O", "out.bin", "https://api.example.com/v1/big", "--user-agent", "ap"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, []string{"wget", "-O", "out.bin", "https://api.example.com/v1/big", "--user-agent", "ap"}, ran)
}

// TestProxyCmd_NoPositional_RunsListenerMode confirms the default
// listener path: zero positional args, just the configured flags.
func TestProxyCmd_NoPositional_RunsListenerMode(t *testing.T) {
	var ran []string
	cmd := cmdProxy()
	cmd.RunE = func(c *cobra.Command, args []string) error { ran = args; return nil }
	cmd.SetArgs([]string{"--connection", "cxn_x", "--upstream-base", "https://api.example.com"})
	require.NoError(t, cmd.Execute())
	assert.Empty(t, ran, "no positional args means listener mode")
}

const proxyProcessEnv = "AUTHPROXY_TEST_SIGNED_PROXY_PROCESS"

// TestProxyProcess runs the CLI entry point inside a subprocess so main's
// exit code is observable without terminating the parent test runner.
func TestProxyProcess(t *testing.T) {
	if os.Getenv(proxyProcessEnv) != "1" {
		return
	}
	separator := slices.Index(os.Args, "--")
	require.NotEqual(t, -1, separator)
	os.Args = append([]string{"ap"}, os.Args[separator+1:]...)
	main()
}

// TestProxyCmdChildExit verifies that the signed CLI preserves the tool's exit
// code and streams after the shared one-shot runner releases its listener.
func TestProxyCmdChildExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses an executable shell script")
	}
	dir := t.TempDir()
	tool := filepath.Join(dir, "curl")
	require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\nprintf 'child stdout\\n'\nprintf 'child stderr\\n' >&2\nexit 7\n"), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Keep signing configuration flags before the curl discriminator.
	args := []string{"-test.run=^TestProxyProcess$", "--", "proxy", "--connection", "cxn_test"}
	args = append(args, executionArgs(t, "http://127.0.0.1:1")[3:]...)
	args = append(args, "curl", "https://example.test/path?q=1")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	process := exec.CommandContext(ctx, os.Args[0], args...)
	process.Env = append(os.Environ(), proxyProcessEnv+"=1")
	var stdout, stderr bytes.Buffer
	process.Stdout = &stdout
	process.Stderr = &stderr

	// Cobra must not append its usage or error text to the child streams.
	var exitErr *exec.ExitError
	require.ErrorAs(t, process.Run(), &exitErr)
	require.Equal(t, 7, exitErr.ExitCode())
	require.Equal(t, "child stdout\n", stdout.String())
	require.Equal(t, "child stderr\n", stderr.String())
}
