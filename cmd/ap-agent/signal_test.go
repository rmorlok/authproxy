//go:build unix

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/stretchr/testify/require"
)

const agentSignalProcessEnv = "AUTHPROXY_TEST_AGENT_SIGNAL_PROCESS"

// TestAgentSignalProcess runs the real CLI entry point in a dedicated process
// so signal delivery and exit status are exercised without modifying the test
// runner's signal handling. The test arguments follow the -- separator.
func TestAgentSignalProcess(t *testing.T) {
	if os.Getenv(agentSignalProcessEnv) != "1" {
		return
	}
	separator := slices.Index(os.Args, "--")
	require.NotEqual(t, -1, separator)
	os.Args = append([]string{"ap-agent"}, os.Args[separator+1:]...)
	main()
}

// agentSignalProcess owns a subprocess and its captured streams. The streams
// and wait error are available once the done channel closes.
type agentSignalProcess struct {
	command     *exec.Cmd
	stdout      bytes.Buffer
	diagnostics bytes.Buffer
	done        chan struct{}
	waitErr     error
}

// newAgentSignalProcess prepares a bounded subprocess and isolated token
// configuration. Callers may configure its stdin before starting it.
func newAgentSignalProcess(t *testing.T, getenv func(string) string, args ...string) *agentSignalProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	p := &agentSignalProcess{done: make(chan struct{})}
	p.command = exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestAgentSignalProcess$", "--"}, args...)...)
	p.command.Env = append(os.Environ(),
		agentSignalProcessEnv+"=1",
		"AUTHPROXY_URL="+getenv("AUTHPROXY_URL"),
		"AUTHPROXY_TOKEN="+getenv("AUTHPROXY_TOKEN"),
		"AUTHPROXY_TOKEN_FILE=",
	)
	p.command.Stdout = &p.stdout
	p.command.Stderr = &p.diagnostics
	return p
}

// start launches the subprocess and arranges for cleanup to reap it even when
// a regression prevents the normal signal-driven exit.
func (p *agentSignalProcess) start(t *testing.T) {
	t.Helper()
	require.NoError(t, p.command.Start())
	go func() {
		p.waitErr = p.command.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = p.command.Process.Kill()
			<-p.done
		}
	})
}

// requireExit verifies the interrupted command exited normally with the
// expected diagnostic, including the absence of any partial stdout result.
func (p *agentSignalProcess) requireExit(t *testing.T, code int, diagnostic string, mayHaveExecuted bool) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not exit after signal")
	}
	var exitErr *exec.ExitError
	require.ErrorAs(t, p.waitErr, &exitErr)
	require.Equal(t, code, exitErr.ExitCode(), p.diagnostics.String())
	require.Empty(t, p.stdout.String())
	checkInvocationFailure(t, &p.diagnostics, diagnostic, mayHaveExecuted)
}

// TestAgentInvocationSIGTERM cancels an in-flight invocation using SIGTERM,
// checking that both new reservations and overwrite staging files are cleaned
// up and that the caller learns the execution outcome is uncertain.
func TestAgentInvocationSIGTERM(t *testing.T) {
	for _, overwrite := range []bool{false, true} {
		name := "new result file"
		if overwrite {
			name = "overwrite previous result"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "result.json")
			const previous = `{"previous":true}`
			args := []string{"tools", "invoke", testToolID, "--result-file", path}
			if overwrite {
				require.NoError(t, os.WriteFile(path, []byte(previous), 0600))
				args = append(args, "--overwrite")
			}
			// Block the response after the server receives the action. The
			// release channel also lets the test server shut down on failure.
			started, release := make(chan struct{}, 1), make(chan struct{})
			defer close(release)
			env, calls := serveAgentInvocation(t, func(_ http.ResponseWriter, r *http.Request, _ api.ToolInvokeRequest) {
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-r.Context().Done():
				case <-release:
				}
			})
			p := newAgentSignalProcess(t, env, args...)
			p.start(t)
			select {
			case <-started:
			case <-p.done:
				t.Fatalf("agent exited before invocation was sent: %v: %s", p.waitErr, p.diagnostics.String())
			case <-time.After(10 * time.Second):
				t.Fatal("agent did not send invocation")
			}

			// Confirm the reservation exists while execution is in flight.
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			staging, err := filepath.Glob(filepath.Join(dir, ".authproxy-result-*"))
			require.NoError(t, err)
			if overwrite {
				require.Equal(t, previous, string(data))
				require.Len(t, staging, 1)
			} else {
				require.Empty(t, data)
				require.Empty(t, staging)
			}

			// Terminating after the request was accepted must produce a
			// cancellation diagnostic and release only our reservation.
			require.NoError(t, p.command.Process.Signal(syscall.SIGTERM))
			p.requireExit(t, exitAPI, "invocation_failed", true)
			require.EqualValues(t, 1, calls.Load())
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			if overwrite {
				require.Len(t, entries, 1)
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, previous, string(data))
			} else {
				require.Empty(t, entries)
			}
		})
	}
}

// TestAgentInvocationSIGINTStdin leaves stdin open after the command begins
// reading it, then sends an interrupt. No action or reservation may occur.
func TestAgentInvocationSIGINTStdin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.json")
	env, calls := serveAgentInvocation(t, func(w http.ResponseWriter, _ *http.Request, _ api.ToolInvokeRequest) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	p := newAgentSignalProcess(t, env, "tools", "invoke", testToolID, "--input", "-", "--result-file", path)
	stdin, err := p.command.StdinPipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = stdin.Close() })
	p.start(t)

	// Writing more than the pipe capacity synchronizes with the CLI starting
	// its read after installing signal handling. Keep the pipe open so it
	// cannot finish reading via EOF before the interrupt arrives.
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(stdin, strings.Repeat(" ", 1<<20))
		written <- err
	}()
	select {
	case err := <-written:
		require.NoError(t, err)
	case <-p.done:
		t.Fatalf("agent exited while reading stdin: %v: %s", p.waitErr, p.diagnostics.String())
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not read stdin")
	}

	// Cancellation during local input must be distinguishable from an
	// interrupted HTTP request that might already have executed the Tool.
	require.NoError(t, p.command.Process.Signal(os.Interrupt))
	p.requireExit(t, exitUsage, "local_error", false)
	require.Zero(t, calls.Load())
	_, err = os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}
