package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// writeDevConfigWith writes the repository's default development config with
// extra appended, and returns the new file's path.
func writeDevConfigWith(t *testing.T, extra string) string {
	t.Helper()
	base, err := os.ReadFile("../../dev_config/default.yaml")
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, append(base, []byte("\n"+extra)...), 0o600))
	return path
}

func TestLoadConfigResourceEvents(t *testing.T) {
	t.Run("a configured retention loads", func(t *testing.T) {
		// The schema check that runs before decoding accepts the block, and
		// the decoded retention replaces the default.
		c, err := LoadConfig(writeDevConfigWith(t, "resourceEvents:\n  retention: 48h\n"))
		require.NoError(t, err)
		require.Equal(t, 48*time.Hour, c.GetRoot().ResourceEvents.GetRetentionOrDefault())
	})

	t.Run("unknown keys in the block fail to load", func(t *testing.T) {
		// The schema still rejects anything it doesn't define.
		_, err := LoadConfig(writeDevConfigWith(t, "resourceEvents:\n  unknown: true\n"))
		require.ErrorContains(t, err, "config schema validation failed")
	})
}
