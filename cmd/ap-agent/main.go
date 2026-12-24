package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/rmorlok/authproxy/internal/cli/apiclient"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/spf13/cobra"
)

const (
	exitTool  = 1
	exitUsage = 2
	exitAPI   = 3
)

// failure is the machine-readable diagnostic written to stderr. HTTPStatus is
// present when AuthProxy returned an HTTP error. Invocation failures include
// whether execution may have occurred and any known execution state.
type failure struct {
	Code            string                 `json:"code"`
	Message         string                 `json:"message"`
	HTTPStatus      int                    `json:"httpStatus,omitempty"`
	MayHaveExecuted *bool                  `json:"mayHaveExecuted,omitempty"`
	ExecutionState  api.ToolExecutionState `json:"executionState,omitempty"`
}

// discoveryError marks a failed API request or invalid API response. Local
// configuration, flags, and output failures remain distinct for callers.
type discoveryError struct{ cause error }

// Error returns the transport's safe diagnostic for the discovery failure.
func (e *discoveryError) Error() string { return e.cause.Error() }

// Unwrap allows the command runner to inspect an API status.
func (e *discoveryError) Unwrap() error { return e.cause }

// main cancels the command on interrupt or termination so it can release any
// result-file reservation and report whether an invocation may have executed.
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run reads stdin and writes the command's result and diagnostics separately.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	return runWithInput(ctx, args, getenv, os.Stdin, stdout, stderr)
}

// runWithInput runs one command with explicit streams. The exit code separates
// formed Tool errors, local errors, and API request or response failures.
func runWithInput(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	root := &cobra.Command{
		Use:           "ap-agent",
		Short:         "Discover and use permitted AuthProxy connections and Tools",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.CompletionOptions.DisableDefaultCmd = true
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)

	proxyCmd := newProxyCommand(getenv)

	root.AddCommand(
		newConnectionsCommand(getenv),
		newToolsCommand(getenv),
		proxyCmd,
		newSchemaCommand(),
	)

	command, err := root.ExecuteContextC(ctx)
	if err != nil {
		// A proxy child owns its raw output and exit status, just as in the
		// signed CLI. The relay has already shut down when RunE returns.
		var childExit *exec.ExitError
		if command == proxyCmd && errors.As(err, &childExit) {
			return childExit.ExitCode()
		}

		// Cobra returns the matched command even when it rejects invocation
		// flags or arguments. Include execution certainty for those local errors.
		if command != nil &&
			command.Name() == "invoke" &&
			command.Parent() != nil &&
			command.Parent().Name() == "tools" {
			code, diagnostic := invocationFailure(err)
			_ = json.NewEncoder(stderr).Encode(diagnostic)
			return code
		}

		exitCode := exitUsage
		diagnostic := failure{
			Code:    "local_error",
			Message: err.Error(),
		}

		var discovery *discoveryError
		if errors.As(err, &discovery) {
			exitCode = exitAPI
			diagnostic.Code = "discovery_failed"
			var response *apiclient.APIError
			if errors.As(err, &response) {
				diagnostic.HTTPStatus = response.StatusCode
				switch response.StatusCode {
				case http.StatusUnauthorized:
					diagnostic.Code = "authentication_failed"
				case http.StatusForbidden:
					diagnostic.Code = "permission_denied"
				}
			}
		}

		_ = json.NewEncoder(stderr).Encode(diagnostic)

		return exitCode
	}

	return 0
}
