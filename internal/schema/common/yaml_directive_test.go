package common

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestYAMLWithSupportedVersion(t *testing.T) {
	const header = "\uFEFF# header\r\n\r\n%TAG !example! tag:example.com,2026:\r\n"
	const body = "\t# version\r\n---\r\nexample: |\r\n  %YAML 1.2\r\n"
	const input = header + "%YAML\t1.2" + body

	// Only the version in the opening directive changes. The caller's buffer,
	// line endings, and matching text inside a block scalar are preserved.
	raw := []byte(input)
	require.Equal(t, header+"%YAML\t1.1"+body, string(yamlWithSupportedVersion(raw)))
	require.Equal(t, input, string(raw))

	for _, directive := range []string{
		"%YAML 1.1", "%YAML 1.20", "%YAML 1.2 extra", "%YAML 1.2# comment",
		"  %YAML 1.2", "# %YAML 1.2", "---\nexample: |\n  %YAML 1.2",
	} {
		t.Run(strings.ReplaceAll(directive, "\n", " "), func(t *testing.T) {
			// Leave all other versions, malformed directives, and scalar text intact.
			require.Equal(t, directive, string(yamlWithSupportedVersion([]byte(directive))))
		})
	}
}
