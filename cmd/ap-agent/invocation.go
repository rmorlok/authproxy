package main

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/cli/apiclient"
	cliinput "github.com/rmorlok/authproxy/internal/cli/input"
	"github.com/rmorlok/authproxy/internal/schema/api"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/spf13/cobra"
)

// newToolInvokeCommand runs one permitted Tool with the host's scoped JWT.
// It validates arguments, output options, and the result-file destination
// before issuing the mutation. A Tool error still yields a rich result.
func newToolInvokeCommand(getenv func(string) string) *cobra.Command {
	var input, resultPath string
	var revision uint64
	var timeout time.Duration
	var overwrite bool
	var output resultOutputOptions
	cmd := &cobra.Command{
		Use:   "invoke <tool-id>",
		Short: "Invoke one permitted Tool",
		Args:  cobra.ExactArgs(1),
	}
	cmd.Flags().StringVar(&input, "input", "{}", "JSON argument object, @file, or - for stdin")
	cmd.Flags().Uint64Var(&revision, "expected-revision", 0, "Require a positive Tool revision before execution (omit for the current revision)")
	cmd.Flags().DurationVar(&timeout, "request-timeout", apiclient.DefaultInvocationTimeout, "Timeout for the invocation request; 0 disables the deadline")
	cmd.Flags().StringVar(&resultPath, "result-file", "", "Write the complete result to a private file and print a manifest (JSON output without a projection)")
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "Replace an existing regular result file (requires --result-file)")
	output.register(cmd)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		id := args[0]
		if err := toolschema.ValidateID(id); err != nil || strings.ContainsAny(id, `/\`) {
			return errors.New("a valid Tool ID is required")
		}
		if timeout < 0 {
			return errors.New("--request-timeout cannot be negative")
		}
		var spec api.ToolInvokeSpec
		if cmd.Flags().Changed("expected-revision") {
			if revision == 0 {
				return errors.New("--expected-revision must be positive")
			}
			spec.ExpectedRevision = &revision
		}
		if resultPath == "" && (cmd.Flags().Changed("result-file") || overwrite) {
			return errors.New("--result-file requires a path")
		}
		if resultPath != "" && (output.format != "json" || output.expression != "") {
			return errors.New("--result-file requires JSON manifest output without a projection")
		}

		// Compile projections and validate the input before loading the token.
		printer, err := output.prepare("Tool invocation")
		if err != nil {
			return err
		}
		spec.Arguments, err = cliinput.ReadArguments(cmd.Context(), input, cmd.InOrStdin())
		if err != nil {
			return err
		}
		client, err := loadClientWithTimeout(getenv, timeout)
		if err != nil {
			return err
		}

		// Reserve the destination before any API call. Cleanup releases an
		// unused reservation and leaves a successfully published result intact.
		var destination *resultFile
		if resultPath != "" {
			destination, err = reserveResultFile(resultPath, overwrite)
			if err != nil {
				return err
			}
			defer destination.Close()
		}

		result, err := client.InvokeTool(cmd.Context(), apid.ID(id), spec)
		if err != nil {
			return err
		}
		var value any = result
		if destination != nil {
			manifest, err := destination.Write(result)
			if err != nil {
				return invocationOutcomeFailure(result, err)
			}
			value = manifest
		}
		if err := printer(cmd.OutOrStdout(), value); err != nil {
			return invocationOutcomeFailure(result, err)
		}
		if result.IsError {
			return invocationOutcomeFailure(result, nil)
		}
		return nil
	}
	return cmd
}

// invocationDiagnostic carries a diagnostic based on a validated Tool result.
// The command runner uses its exit code even when writing the result fails.
type invocationDiagnostic struct {
	diagnostic failure
	exitCode   int
}

// Error returns the diagnostic's safe message.
func (e *invocationDiagnostic) Error() string { return e.diagnostic.Message }

// invocationOutcomeFailure records the known outcome if a Tool reports an
// error or if the CLI cannot print or save its result after execution.
func invocationOutcomeFailure(result *api.ToolResult, outputErr error) *invocationDiagnostic {
	state := api.ToolExecutionStateCompleted
	if result.Error != nil {
		state = result.Error.ExecutionState
	}
	diagnostic := failure{
		MayHaveExecuted: util.ToPtr(state != api.ToolExecutionStateNotStarted),
		ExecutionState:  state,
	}
	if outputErr != nil {
		diagnostic.Code = "output_failed"
		diagnostic.Message = outputErr.Error()
		return &invocationDiagnostic{diagnostic: diagnostic, exitCode: exitUsage}
	}

	diagnostic.Code = result.Error.Code
	diagnostic.Message = result.Error.Message
	return &invocationDiagnostic{diagnostic: diagnostic, exitCode: exitTool}
}

// invocationFailure distinguishes local errors, API refusals and uncertain
// failures, and errors returned with a formed Tool result. Only validated,
// public Tool errors may contribute result messages to the diagnostic.
func invocationFailure(err error) (int, failure) {
	var outcome *invocationDiagnostic
	if errors.As(err, &outcome) {
		return outcome.exitCode, outcome.diagnostic
	}

	diagnostic := failure{
		Code:            "local_error",
		Message:         err.Error(),
		MayHaveExecuted: util.ToPtr(false),
	}
	var invocation *apiclient.InvocationError
	if !errors.As(err, &invocation) || errors.Is(err, apiclient.ErrInvalidToolInvocation) {
		return exitUsage, diagnostic
	}

	diagnostic.Code = "invocation_failed"
	diagnostic.MayHaveExecuted = util.ToPtr(invocation.MayHaveExecuted)
	var response *apiclient.APIError
	if errors.As(err, &response) {
		diagnostic.HTTPStatus = response.StatusCode
		switch response.StatusCode {
		case http.StatusBadRequest:
			diagnostic.Code = "invalid_request"
		case http.StatusUnauthorized:
			diagnostic.Code = "authentication_failed"
		case http.StatusForbidden:
			diagnostic.Code = "permission_denied"
		case http.StatusNotFound:
			diagnostic.Code = "tool_not_found"
		case http.StatusConflict:
			diagnostic.Code = "TOOL_REVISION_CHANGED"
		case http.StatusRequestEntityTooLarge:
			diagnostic.Code = "request_too_large"
		}
	}
	return exitAPI, diagnostic
}
