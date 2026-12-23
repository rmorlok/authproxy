package main

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/rmorlok/authproxy/cmd/cli/config"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/cli/apiclient"
	cliinput "github.com/rmorlok/authproxy/internal/cli/input"
	clioutput "github.com/rmorlok/authproxy/internal/cli/output"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/spf13/cobra"
)

// defaultInvokeTimeout exceeds the server's default 60-second Tool execution
// limit, leaving time for admission and response transfer so that a slow Tool
// can still report its result.
const defaultInvokeTimeout = 90 * time.Second

// cmdInvoke executes one Tool using the configured signing credentials and
// renders its unwrapped result. A formed Tool error still produces output and
// causes the command to fail. No failure triggers another invocation.
func cmdInvoke() *cobra.Command {
	var input, output, expression string
	var revision uint64
	var allowMissing bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:          "invoke TOOL_ID",
		Short:        "Invoke a Tool and print its result",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
	}
	resolver := config.WithConfigParams(cmd)
	cmd.Flags().StringVar(&input, "input", "{}", "JSON argument object, @file, or - for stdin")
	cmd.Flags().Uint64Var(&revision, "expected-revision", 0, "Require this Tool revision before execution")
	cmd.Flags().StringVarP(&output, "output", "o", "json", "Output: json, yaml, go-template[-file], jsonpath[-file], jsonpath-as-json")
	cmd.Flags().StringVar(&expression, "template", "", "Go-template or JSONPath expression, or path with a file output format")
	cmd.Flags().BoolVar(&allowMissing, "allow-missing-template-keys", true, "Ignore missing fields in templates and JSONPath")
	cmd.Flags().DurationVar(&timeout, "request-timeout", defaultInvokeTimeout, "Timeout for the invocation request; 0 disables the deadline")

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := toolschema.ValidateID(args[0]); err != nil {
			return errors.New("a Tool ID is required")
		}
		if timeout < 0 {
			return errors.New("--request-timeout cannot be negative")
		}
		var spec schemaapi.ToolInvokeSpec
		if cmd.Flags().Changed("expected-revision") {
			if revision == 0 {
				return errors.New("--expected-revision must be positive")
			}
			spec.ExpectedRevision = &revision
		}

		// Parse the projection before reading input or resolving credentials.
		// Invalid local flags must never cause an invocation to start.
		print, err := clioutput.NewResultPrinter("Tool invocation", output, expression, allowMissing)
		if err != nil {
			return err
		}
		spec.Arguments, err = cliinput.ReadArguments(input, cmd.InOrStdin())
		if err != nil {
			return err
		}
		client, err := resolver.ResolveApplyClient(timeout)
		if err != nil {
			return err
		}

		// Invoke by immutable ID without a separate management read, which
		// would require permissions beyond the Tool's declared aliases.
		result, err := client.InvokeTool(cmd.Context(), apid.ID(args[0]), spec)
		if err != nil {
			var apiError *apiclient.APIError
			if errors.As(err, &apiError) && apiError.StatusCode == http.StatusConflict {
				return fmt.Errorf("TOOL_REVISION_CHANGED (%w)", err)
			}
			return err
		}
		if err := print(cmd.OutOrStdout(), result); err != nil {
			return fmt.Errorf("Tool invocation may have executed but output failed: %w", err)
		}
		if result.IsError {
			// The complete public error, including any details and execution
			// state, has already been printed or projected on stdout.
			return fmt.Errorf("Tool invocation failed (%s, executionState=%s)", result.Error.Code, result.Error.ExecutionState)
		}
		return nil
	}
	return cmd
}
