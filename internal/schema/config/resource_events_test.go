package config

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/thirdparty/jsonschema"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

func TestResourceEventsRetention(t *testing.T) {
	// Without the block or its retention, events are kept for the default.
	require.Equal(t, DefaultResourceEventRetention, (*ResourceEvents)(nil).GetRetentionOrDefault())
	require.Equal(t, DefaultResourceEventRetention, (&ResourceEvents{}).GetRetentionOrDefault())

	// A configured retention decodes from a human duration and replaces it.
	var root Root
	require.NoError(t, util.DecodeYAMLStrict([]byte("resourceEvents:\n  retention: 48h\n"), &root))
	require.Equal(t, 48*time.Hour, root.ResourceEvents.GetRetentionOrDefault())

	// Unknown keys in the block are rejected.
	require.Error(t, util.DecodeYAMLStrict([]byte("resourceEvents:\n  unknown: true\n"), &root))
}

func TestResourceEventsValidate(t *testing.T) {
	// An absent block or retention is valid.
	require.NoError(t, (*ResourceEvents)(nil).Validate(nil))
	require.NoError(t, (&ResourceEvents{}).Validate(nil))

	// A zero retention would purge events as soon as they are published, so
	// root validation reports it at its path.
	root := &Root{ResourceEvents: &ResourceEvents{Retention: &HumanDuration{}}}
	require.ErrorContains(t, root.Validate(), "$.resourceEvents.retention")
}

// TestResourceEventsSchema checks the published configuration schema accepts
// the block, since config loading validates against it before decoding.
func TestResourceEventsSchema(t *testing.T) {
	c := jsonschema.NewCompiler()
	for _, path := range []string{
		"../resources/namespace/schema.json", "../resources/meta/schema.json", "../auth/schema.json",
		"../common/schema.json", "../resources/connectors/schema-oauth.json", "../resources/connectors/schema.json",
		"../resources/key/schema.json", "../resources/actor/schema.json", "../resources/rate_limit/schema.json",
	} {
		loadSchema(t, c, path)
	}
	schema, err := c.Compile(loadSchema(t, c, "./schema.json"))
	require.NoError(t, err)

	// The block and a human-duration retention are accepted.
	for _, source := range []string{`{"resourceEvents":{}}`, `{"resourceEvents":{"retention":"48h"}}`} {
		var value any
		require.NoError(t, json.Unmarshal([]byte(source), &value))
		require.NoError(t, schema.Validate(value), source)
	}

	// Unknown keys and a non-duration retention are rejected.
	for _, source := range []string{`{"resourceEvents":{"unknown":true}}`, `{"resourceEvents":{"retention":60}}`} {
		var value any
		require.NoError(t, json.Unmarshal([]byte(source), &value))
		require.Error(t, schema.Validate(value), source)
	}
}
