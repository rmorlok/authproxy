package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/signal"

	"github.com/rmorlok/authproxy/internal/cli/apiclient"
	"github.com/spf13/cobra"
)

const (
	exitUsage = 2
	exitAPI   = 3
)

// failure is the machine-readable diagnostic written to stderr. HTTPStatus is
// present when AuthProxy returned an HTTP error. Messages contain no API body.
type failure struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"httpStatus,omitempty"`
}

// discoveryError marks a failed API request or invalid API response. Local
// configuration, flags, and output failures remain distinct for callers.
type discoveryError struct{ cause error }

// Error returns the transport's safe diagnostic for the discovery failure.
func (e *discoveryError) Error() string { return e.cause.Error() }

// Unwrap allows the command runner to inspect an API status.
func (e *discoveryError) Unwrap() error { return e.cause }

// main runs one command and cancels the request when the process is interrupted.
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run prints formatted results to stdout and one JSON diagnostic to stderr on
// failure. It returns 2 for local errors and 3 for discovery failures.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	root := &cobra.Command{
		Use:           "ap-agent",
		Short:         "Discover permitted AuthProxy connections and Tools",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.CompletionOptions.DisableDefaultCmd = true
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.AddCommand(newConnectionsCommand(getenv), newToolsCommand(getenv))

	if err := root.ExecuteContext(ctx); err != nil {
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
