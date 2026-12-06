package main

import (
	"fmt"
	"math"

	"github.com/rmorlok/authproxy/internal/apid"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	"github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/spf13/cobra"
)

// cmdMigrateToolSet submits a migration for one installed binding and prints
// the task acknowledgment after the API accepts it.
func cmdMigrateToolSet() *cobra.Command {
	var connection, namespace string
	var generation uint64
	var timeoutSeconds int64
	cmd := &cobra.Command{
		Use:          "migrate ID_OR_NAME",
		Short:        "Start migration of a connection's ToolSet binding",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
	}
	output := toolResourceFlags(cmd, "json")
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "Exact ToolSet namespace (required for a name)")
	cmd.Flags().StringVar(&connection, "connection", "", "Connection ID for the installed binding (required)")
	cmd.Flags().Uint64Var(&generation, "generation", 0, "Primary or active generation to apply (required)")
	cmd.Flags().Int64Var(&timeoutSeconds, "timeout-seconds", 0, "Background migration timeout in seconds (server default 600)")

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := connectionschema.ValidateID(connection); err != nil {
			return fmt.Errorf("--connection must be a connection ID")
		}
		if generation == 0 || generation > math.MaxInt64 {
			return fmt.Errorf("--generation must be a positive signed 64-bit integer")
		}
		target, err := toolResourceTarget(toolsets.ToolSetKind, apid.PrefixToolSet, args[0], namespace)
		if err != nil {
			return err
		}

		ref := toolsets.NewToolSetReference(apid.ID(target.Metadata.ID))
		ref.Generation = generation
		if ref.ID == "" {
			// The action resolves exact names with generation-read access.
			ref.Name, ref.Namespace = target.Metadata.Name, target.Metadata.Namespace
		}
		spec := schemaapi.ConnectionToolSetGenerationMigrationSpec{ToolSetRef: ref}
		if cmd.Flags().Changed("timeout-seconds") {
			if timeoutSeconds < 1 || timeoutSeconds > schemaapi.ConnectionToolSetMigrationMaxTimeoutSeconds {
				return fmt.Errorf("--timeout-seconds must be between 1 and %d", schemaapi.ConnectionToolSetMigrationMaxTimeoutSeconds)
			}
			spec.TimeoutSeconds = &timeoutSeconds
		}

		client, printer, err := output.prepare()
		if err != nil {
			return err
		}
		if ref.ID != "" && namespace != "" {
			// Treat an explicitly supplied namespace as an assertion on the ID.
			id, err := resolveToolResourceID(cmd.Context(), client, target)
			if err != nil {
				return err
			}
			spec.ToolSetRef.ID = id.String()
		}
		result, err := client.MigrateToolSetBinding(cmd.Context(), apid.ID(connection), spec)
		if err != nil {
			return err
		}

		if output.output == "name" {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "task/%s\n", result.Status.TaskID)
		} else {
			err = output.writeValues(cmd, printer, []any{result}, true)
		}
		if err != nil {
			return fmt.Errorf("ToolSet migration was accepted but output failed: %w", err)
		}
		return nil
	}
	return cmd
}
