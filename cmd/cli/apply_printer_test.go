package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestApplyPrinterKeepsLegacyNumericFormatting checks that ap continues to
// expose JSON numbers as float64 to existing Go templates.
func TestApplyPrinterKeepsLegacyNumericFormatting(t *testing.T) {
	// A sanitized resource can contain json.Number. ap normalizes that value
	// before execution, so the existing floating-point format still applies.
	project, err := newApplyPrinter("go-template", `{{printf "%.0f" .revision}}`, true)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, project(&out, map[string]any{"revision": json.Number("23")}))
	require.Equal(t, "23", out.String())
}

// TestApplyPrinterRedactsAndValidatesBeforeExecution verifies that templates
// receive the sanitized apply view at the command boundary.
func TestApplyPrinterRedactsAndValidatesBeforeExecution(t *testing.T) {
	// Format the entire dry-run result, including a submitted write-only field.
	cmd := cmdApply()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(bytes.NewBufferString("apiVersion: authproxy.net/v1alpha1\nkind: Actor\nmetadata: {name: worker, namespace: root}\nspec: {signingKey: {sharedKey: {value: TOPSECRET}}}"))
	cmd.SetArgs([]string{"-f", "-", "--dry-run=client", "-o", "go-template={{printf \"%v\" .}}"})
	require.NoError(t, cmd.Execute())
	require.NotContains(t, out.String(), "TOPSECRET")
}
