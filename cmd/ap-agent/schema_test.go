package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// commandSchemaResponse decodes the public command schema independently of the
// production types so a change to an emitted JSON field breaks the test.
type commandSchemaResponse struct {
	SchemaVersion int                            `json:"schemaVersion"`
	Name          string                         `json:"name"`
	Commands      []commandSchemaResponseCommand `json:"commands"`
}

type commandSchemaResponseCommand struct {
	Path                 []string                        `json:"path"`
	Summary              string                          `json:"summary"`
	Usage                string                          `json:"usage"`
	Arguments            []commandSchemaResponseArgument `json:"arguments"`
	Flags                []commandSchemaResponseFlag     `json:"flags"`
	FlagsBeforeArguments bool                            `json:"flagsBeforeArguments"`
	RequiresCredentials  bool                            `json:"requiresCredentials"`
	Output               string                          `json:"output"`
}

type commandSchemaResponseArgument struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Required    bool     `json:"required"`
	Variadic    bool     `json:"variadic"`
	Choices     []string `json:"choices"`
}

type commandSchemaResponseFlag struct {
	Name          string `json:"name"`
	Shorthand     string `json:"shorthand"`
	Type          string `json:"type"`
	Description   string `json:"description"`
	DefaultValue  string `json:"defaultValue"`
	Required      bool   `json:"required"`
	ImplicitValue string `json:"implicitValue"`
}

// TestAgentCommandSchema verifies that hosts can discover all of the CLI's
// executable commands and construct their argv without a token or API URL.
func TestAgentCommandSchema(t *testing.T) {
	// Reading the local command schema must not inspect environment variables.
	getenv := func(key string) string {
		t.Errorf("schema unexpectedly accessed environment key %q", key)
		return testBearer
	}
	var out, diagnostics bytes.Buffer
	require.Zero(t, run(t.Context(), []string{"schema"}, getenv, &out, &diagnostics), diagnostics.String())
	require.Empty(t, diagnostics.String())
	require.NotContains(t, out.String(), testBearer)
	var response commandSchemaResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &response))
	require.Equal(t, 1, response.SchemaVersion)
	require.Equal(t, "ap-agent", response.Name)

	// Each result command exposes the same output flags with their actual types,
	// shorthand, defaults, and values accepted without an explicit argument.
	outputFlags := []commandSchemaResponseFlag{
		{Name: "output", Type: "string", Shorthand: "o", DefaultValue: "json"},
		{Name: "template", Type: "string"},
		{Name: "allow-missing-template-keys", Type: "bool", DefaultValue: "true", ImplicitValue: "true"},
	}
	type expectedCommand struct {
		arguments            []commandSchemaResponseArgument
		flags                []commandSchemaResponseFlag
		flagsBeforeArguments bool
		requiresCredentials  bool
		output               string
	}
	expected := map[string]expectedCommand{
		"connections list": {
			flags: append([]commandSchemaResponseFlag{
				{Name: "limit", Type: "int", DefaultValue: "5"},
				{Name: "continue", Type: "string"},
			}, outputFlags...),
			requiresCredentials: true,
			output:              "projectable",
		},
		"tools search": {
			arguments: []commandSchemaResponseArgument{{Name: "query"}},
			flags: append([]commandSchemaResponseFlag{
				{Name: "limit", Type: "int", DefaultValue: "5"},
				{Name: "schema", Type: "string", DefaultValue: "compact"},
				{Name: "label-selector", Type: "string"},
				{Name: "tool-set-id", Type: "string"},
				{Name: "order-by", Type: "string"},
				{Name: "include-unavailable", Type: "bool", DefaultValue: "false", ImplicitValue: "true"},
				{Name: "continue", Type: "string"},
			}, outputFlags...),
			requiresCredentials: true,
			output:              "projectable",
		},
		"tools describe": {
			arguments: []commandSchemaResponseArgument{{Name: "tool-id", Required: true}},
			flags: append([]commandSchemaResponseFlag{
				{Name: "schema", Type: "string", DefaultValue: "full"},
			}, outputFlags...),
			requiresCredentials: true,
			output:              "projectable",
		},
		"tools invoke": {
			arguments: []commandSchemaResponseArgument{{Name: "tool-id", Required: true}},
			flags: append([]commandSchemaResponseFlag{
				{Name: "input", Type: "string", DefaultValue: "{}"},
				{Name: "expected-revision", Type: "uint64", DefaultValue: "0"},
				{Name: "request-timeout", Type: "duration", DefaultValue: "1m30s"},
				{Name: "result-file", Type: "string"},
				{Name: "overwrite", Type: "bool", DefaultValue: "false", ImplicitValue: "true"},
			}, outputFlags...),
			requiresCredentials: true,
			output:              "projectable",
		},
		"proxy": {
			arguments: []commandSchemaResponseArgument{
				{Name: "program", Choices: []string{"curl", "wget"}},
				{Name: "args", Variadic: true},
			},
			flags: []commandSchemaResponseFlag{
				{Name: "connection", Type: "string", Required: true},
				{Name: "upstream-base", Type: "string"},
				{Name: "ip", Type: "string", DefaultValue: "127.0.0.1"},
				{Name: "port", Type: "int", DefaultValue: "9999"},
			},
			flagsBeforeArguments: true,
			requiresCredentials:  true,
			output:               "raw",
		},
		"schema": {output: "json"},
	}

	// Verify every registered application command exactly once. The schema
	// excludes help/completion commands and Cobra's implicit help flags.
	require.Len(t, response.Commands, len(expected))
	for _, command := range response.Commands {
		name := strings.Join(command.Path, " ")
		want, exists := expected[name]
		require.True(t, exists, "unexpected or duplicate command %q", name)
		delete(expected, name)
		t.Run(name, func(t *testing.T) {
			require.NotEmpty(t, command.Summary)
			require.Contains(t, command.Usage, "ap-agent "+name)
			require.Equal(t, want.flagsBeforeArguments, command.FlagsBeforeArguments)
			require.Equal(t, want.requiresCredentials, command.RequiresCredentials)
			require.Equal(t, want.output, command.Output)
			require.NotNil(t, command.Arguments, "empty arguments must be an array")
			require.NotNil(t, command.Flags, "empty flags must be an array")
			for i := range command.Arguments {
				require.NotEmpty(t, command.Arguments[i].Description)
				command.Arguments[i].Description = ""
			}
			// Positional argument order is part of the argv contract.
			require.Equal(t, len(want.arguments), len(command.Arguments))
			for i := range want.arguments {
				require.Equal(t, want.arguments[i], command.Arguments[i])
			}
			for i := range command.Flags {
				require.NotEmpty(t, command.Flags[i].Description)
				command.Flags[i].Description = ""
			}
			require.ElementsMatch(t, want.flags, command.Flags)
		})
	}
	require.Empty(t, expected)

	// Repeated calls yield the same JSON regardless of credential values.
	var again bytes.Buffer
	require.Zero(t, run(t.Context(), []string{"schema"}, func(string) string { return "" }, &again, &diagnostics))
	require.Empty(t, diagnostics.String())
	require.Equal(t, out.String(), again.String())
}

// TestAgentCommandSchemaLocalErrors verifies local help, argument validation,
// and output failure behavior without trying to authenticate.
func TestAgentCommandSchemaLocalErrors(t *testing.T) {
	getenv := func(key string) string {
		t.Errorf("schema unexpectedly accessed environment key %q", key)
		return ""
	}
	var out, diagnostics bytes.Buffer
	require.Zero(t, run(t.Context(), []string{"--help"}, getenv, &out, &diagnostics))
	require.Contains(t, out.String(), "schema")
	require.Empty(t, diagnostics.String())
	out.Reset()
	require.Zero(t, run(t.Context(), []string{"schema", "--help"}, getenv, &out, &diagnostics))
	require.Contains(t, out.String(), "ap-agent schema")
	require.Empty(t, diagnostics.String())

	// Invalid flags and positional arguments return the standard local
	// diagnostic on stderr without emitting any schema on stdout.
	for _, args := range [][]string{{"schema", "unexpected"}, {"schema", "--unknown"}, {"schema", "--output", "yaml"}} {
		out.Reset()
		diagnostics.Reset()
		require.Equal(t, exitUsage, run(t.Context(), args, getenv, &out, &diagnostics))
		require.Empty(t, out.String())
		var got failure
		require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &got))
		require.Equal(t, "local_error", got.Code)
		require.NotEmpty(t, got.Message)
	}

	// A short output write reports a local error instead of claiming success.
	diagnostics.Reset()
	require.Equal(t, exitUsage, run(t.Context(), []string{"schema"}, getenv, shortWriter{}, &diagnostics))
	var got failure
	require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &got))
	require.Equal(t, "local_error", got.Code)
	require.Contains(t, got.Message, io.ErrShortWrite.Error())
}
