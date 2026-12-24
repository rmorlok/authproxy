package main

import (
	"fmt"
	"strings"

	clioutput "github.com/rmorlok/authproxy/internal/cli/output"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// agentCommandSchema is the versioned, local description of the commands
// supported by this binary. It describes syntax and output, independent of
// the permissions of any particular actor or JWT.
type agentCommandSchema struct {
	SchemaVersion int             `json:"schemaVersion"`
	Name          string          `json:"name"`
	Commands      []commandSchema `json:"commands"`
}

// commandSchema describes the arguments a host can use to invoke one runnable
// command. Path contains the command words after the executable name.
type commandSchema struct {
	Path                 []string                `json:"path"`
	Summary              string                  `json:"summary"`
	Usage                string                  `json:"usage"`
	Arguments            []commandArgumentSchema `json:"arguments"`
	Flags                []commandFlagSchema     `json:"flags"`
	FlagsBeforeArguments bool                    `json:"flagsBeforeArguments"`
	RequiresCredentials  bool                    `json:"requiresCredentials"`
	// Output identifies the stdout contract: projectable results, raw proxy
	// streams, or the fixed JSON command schema.
	Output string `json:"output"`
}

// commandArgumentSchema describes a positional argument in argv order.
// A variadic argument consumes the remaining words; choices, if present,
// list its accepted values.
type commandArgumentSchema struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Required    bool     `json:"required"`
	Variadic    bool     `json:"variadic"`
	Choices     []string `json:"choices,omitempty"`
}

// commandFlagSchema describes a registered CLI flag. DefaultValue and
// ImplicitValue use the text accepted in argv, including for numeric,
// Boolean, and duration values. ImplicitValue is present when a flag can
// be passed without an explicit value.
type commandFlagSchema struct {
	Name          string `json:"name"`
	Shorthand     string `json:"shorthand,omitempty"`
	Type          string `json:"type"`
	Description   string `json:"description"`
	DefaultValue  string `json:"defaultValue"`
	Required      bool   `json:"required"`
	ImplicitValue string `json:"implicitValue,omitempty"`
}

// newSchemaCommand prints the public command vocabulary as JSON with the same
// local output error handling as the other agent commands. Constructing the
// schema never opens a token file or sends an API request.
func newSchemaCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "schema",
		Short: "Print the machine-readable command schema",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			schema, err := describeAgentCommands(cmd.Root())
			if err != nil {
				return err
			}
			printer, err := clioutput.NewResultPrinter("command schema", "json", "", true)
			if err != nil {
				return err
			}
			return printer(cmd.OutOrStdout(), schema)
		},
	}
}

// describeAgentCommands obtains usage, descriptions, and flag metadata from the
// actual Cobra command tree. Cobra positional validators are functions without
// introspectable argument metadata, so declare those details and the output
// contract explicitly. Require metadata for every runnable public command to
// avoid silently omitting a newly registered command.
func describeAgentCommands(root *cobra.Command) (agentCommandSchema, error) {
	details := map[string]commandSchema{
		"connections list": {RequiresCredentials: true, Output: "projectable"},
		"tools search": {
			Arguments:           []commandArgumentSchema{{Name: "query", Description: "Free-text Tool search query"}},
			RequiresCredentials: true,
			Output:              "projectable",
		},
		"tools describe": {
			Arguments:           []commandArgumentSchema{{Name: "tool-id", Description: "ID of the Tool to describe", Required: true}},
			RequiresCredentials: true,
			Output:              "projectable",
		},
		"tools invoke": {
			Arguments:           []commandArgumentSchema{{Name: "tool-id", Description: "ID of the Tool to invoke", Required: true}},
			RequiresCredentials: true,
			Output:              "projectable",
		},
		"proxy": {
			Arguments: []commandArgumentSchema{
				{Name: "program", Description: "Optional one-shot HTTP client", Choices: []string{"curl", "wget"}},
				{Name: "args", Description: "Arguments passed to the selected HTTP client, including its URL", Variadic: true},
			},
			FlagsBeforeArguments: true,
			RequiresCredentials:  true,
			Output:               "raw",
		},
		"schema": {Output: "json"},
	}
	schema := agentCommandSchema{SchemaVersion: 1, Name: root.Name(), Commands: make([]commandSchema, 0, len(details))}

	var visit func(*cobra.Command) error
	visit = func(cmd *cobra.Command) error {
		if cmd.Runnable() {
			path := strings.Fields(cmd.CommandPath())[1:]
			key := strings.Join(path, " ")
			detail, ok := details[key]
			if !ok {
				return fmt.Errorf("missing command schema metadata for %s", key)
			}
			detail.Path = path
			detail.Summary = cmd.Short
			detail.Usage = cmd.UseLine()
			if detail.Arguments == nil {
				detail.Arguments = []commandArgumentSchema{}
			}
			detail.Flags = describeCommandFlags(cmd)
			schema.Commands = append(schema.Commands, detail)
			delete(details, key)
		}
		for _, child := range cmd.Commands() {
			// IsAvailableCommand excludes Cobra's help command and hidden or
			// deprecated commands. Command groups only contribute their children.
			if child.IsAvailableCommand() {
				if err := visit(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := visit(root); err != nil {
		return agentCommandSchema{}, err
	}
	if len(details) != 0 {
		return agentCommandSchema{}, fmt.Errorf("command schema contains metadata for an unavailable command")
	}
	return schema, nil
}

// describeCommandFlags captures declared defaults, rather than the values
// parsed from the current invocation. The general Cobra help flag is omitted
// from application command metadata. Initializing it also merges inherited
// flags into the command's flag set.
func describeCommandFlags(cmd *cobra.Command) []commandFlagSchema {
	cmd.InitDefaultHelpFlag()
	flags := []commandFlagSchema{}
	cmd.Flags().VisitAll(func(flag *pflag.Flag) {
		if flag.Hidden || flag.Deprecated != "" || flag.Name == "help" {
			return
		}
		required := flag.Annotations[cobra.BashCompOneRequiredFlag]
		flags = append(flags, commandFlagSchema{
			Name:          flag.Name,
			Shorthand:     flag.Shorthand,
			Type:          flag.Value.Type(),
			Description:   flag.Usage,
			DefaultValue:  flag.DefValue,
			Required:      len(required) > 0 && required[0] == "true",
			ImplicitValue: flag.NoOptDefVal,
		})
	})
	return flags
}
