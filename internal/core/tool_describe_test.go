package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

const (
	// These schemas include both descriptive annotations and application data
	// with the same member names, plus a number outside float64's exact range.
	toolDescriptorInputSchemaForTest        = `{"type":"object","description":"input guidance","examples":[{"limit":1}],"required":["limit","description"],"properties":{"limit":{"type":"integer","maximum":9007199254740993,"description":"limit guidance","examples":[1]},"description":{"type":"object","description":"field guidance","const":{"description":"instance data","examples":["item"]}}}}`
	compactToolDescriptorInputSchemaForTest = `{"type":"object","required":["limit","description"],"properties":{"limit":{"type":"integer","maximum":9007199254740993},"description":{"type":"object","const":{"description":"instance data","examples":["item"]}}}}`
)

// newToolDescribeFixture supplies display names from the same snapshot that
// captures the definition and connection used for authorization.
func newToolDescribeFixture(t *testing.T, verbs ...string) *toolAuthorizationFixture {
	t.Helper()
	f := newToolAuthorizationFixture(t, verbs)
	f.snapshot.ToolName = "contact-lookup"
	f.snapshot.ToolSetName = "directory-tools"
	f.snapshot.Connection.Name = "directory-account"
	return f
}

// TestDescribeToolOmitsInvalidUTF8Guidance verifies that corrupt text from a
// stored annotation is omitted independently of the other display field.
func TestDescribeToolOmitsInvalidUTF8Guidance(t *testing.T) {
	const verb = "tool:contacts.lookup"
	for _, test := range []struct {
		name         string
		usage        string
		examples     string
		wantUsage    string
		wantExamples string
	}{
		{"invalid usage", "bad\xfftext", `[{"limit":1}]`, "", `[{"limit":1}]`},
		{"invalid examples", "Look up a contact.", "[{\"name\":\"bad\xfftext\"}]", "Look up a contact.", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newToolDescribeFixture(t, verb)
			f.snapshot.ToolUsage, f.snapshot.ToolExamples = test.usage, test.examples
			auth := toolInvocationAuth(toolInvocationGrant(verb), nil)
			expectHTTPToolDefinition(t, f)

			// Description stays available even if the connection is disabled and
			// one of its Tool's display annotations cannot be projected.
			got, err := f.service.DescribeTool(t.Context(), auth, f.snapshot.Revision.ToolId, api.ToolSchemaDetailFull)
			require.NoError(t, err)
			require.NoError(t, got.Validate(nil))
			require.Equal(t, test.wantUsage, got.Usage)
			require.Equal(t, test.wantExamples, string(got.Examples))
		})
	}
}

// TestDescribeToolReturnsSafeGeneratedDescriptor checks the read-only
// projection for a generated Tool from an exact Tool-only grant.
func TestDescribeToolReturnsSafeGeneratedDescriptor(t *testing.T) {
	const verb = "tool:contacts.lookup"
	f := newToolDescribeFixture(t, verb)
	f.snapshot.Connection.State = database.ConnectionStateConfigured
	f.snapshot.Connection.HealthState = database.ConnectionHealthStateUnhealthy
	f.snapshot.Connection.Labels = database.Labels{"owner": "private-label-value"}
	f.snapshot.Connection.Annotations = database.Annotations{"note": "private-annotation-value"}
	f.definition.InputSchema = common.RawJSON(`{"type":"object","properties":{"limit":{"type":"integer","maximum":9007199254740993}}}`)
	f.definition.OutputSchema = common.RawJSON(`false`)
	f.definition.Hints = &toolschema.BehavioralHints{ReadOnly: util.ToPtr(true), Destructive: util.ToPtr(false)}
	f.definition.Limits = &toolschema.ExecutionLimits{MaxRequests: util.ToPtr(2)}
	ctx := t.Context()
	auth := toolInvocationAuth(toolInvocationGrant(verb), toolInvocationGrant(verb))

	// Only definition decryption and the pinned connector's capability check
	// are expected. Reading configuration, credentials, or HTTP is unexpected.
	expectHTTPToolDefinition(t, f)
	f.encrypt.EXPECT().DecryptString(ctx, f.snapshot.Connector.EncryptedDefinition).
		Return(`{"auth":{"type":"no-auth"},"javascript":"throw 'private connector helper'"}`, nil)
	got, err := f.service.DescribeTool(ctx, auth, f.snapshot.Revision.ToolId, "")
	require.NoError(t, err)
	require.NoError(t, got.Validate(nil))

	// Public identities, authored hints, and exact schemas come from this capture.
	require.Equal(t, f.snapshot.Revision.ToolId.String(), got.ToolID)
	require.Equal(t, f.snapshot.Revision.Revision, got.Revision)
	require.EqualValues(t, f.snapshot.ToolName, got.Name)
	require.Equal(t, f.definition.Description, got.Description)
	require.Equal(t, api.ToolConnectionIdentity{ID: f.snapshot.Connection.Id.String(), Name: "directory-account"}, got.Connection)
	require.Equal(t, &api.ToolSetIdentity{ID: f.snapshot.ToolSetId.String(), Name: "directory-tools", Generation: 3}, got.ToolSet)
	require.Nil(t, got.CatalogRevision)
	require.Equal(t, &api.ToolDescriptorHints{
		ReadOnly:    &api.ToolHint{Value: true, Provenance: api.ToolHintProvenanceAdministrator},
		Destructive: &api.ToolHint{Value: false, Provenance: api.ToolHintProvenanceAdministrator},
	}, got.Hints)
	require.Equal(t, api.ToolSchemaDetailFull, got.Schema)
	require.Equal(t, f.definition.InputSchema, got.InputSchema)
	require.Equal(t, f.definition.OutputSchema, got.OutputSchema)

	// Probe health is visible separately and cannot make a configured Tool unready.
	require.Equal(t, api.ToolReadiness{State: api.ToolReadinessStateReady}, got.Readiness)
	require.Equal(t, &connectionschema.ConnectionHealthStatus{State: connectionschema.ConnectionHealthStateUnhealthy}, got.ConnectionHealth)

	// The wire representation exposes no private connection metadata or executor fields.
	encoded, err := json.Marshal(got)
	require.NoError(t, err)
	for _, private := range []string{
		verb, f.snapshot.Connection.ConnectorId.String(), f.snapshot.Connection.Namespace,
		f.snapshot.Connection.EncryptedConfiguration.Data, f.definition.ProxyHTTP.URL,
		"private-label-value", "private-annotation-value", "private connector helper",
		`"verbs"`, `"proxyHttp"`, `"javascript"`, `"limits"`, `"usage"`, `"examples"`,
	} {
		require.NotContains(t, string(encoded), private)
	}

	// An explicit full request returns fresh schema bytes for each descriptor.
	got.InputSchema[0] = '['
	got.OutputSchema[0] = 't'
	expectHTTPToolDefinition(t, f)
	f.encrypt.EXPECT().DecryptString(ctx, f.snapshot.Connector.EncryptedDefinition).Return(`{"auth":{"type":"no-auth"}}`, nil)
	again, err := f.service.DescribeTool(ctx, auth, f.snapshot.Revision.ToolId, api.ToolSchemaDetailFull)
	require.NoError(t, err)
	require.Equal(t, f.definition.InputSchema, again.InputSchema)
	require.Equal(t, f.definition.OutputSchema, again.OutputSchema)
}

// TestDescribeToolCompactSchemas checks compact schemas preserve constraints,
// instance data, boolean outputs, and omitted outputs. Full detail stays intact.
func TestDescribeToolCompactSchemas(t *testing.T) {
	const verb = "tool:contacts.lookup"
	for _, tc := range []struct {
		name    string
		output  common.RawJSON
		compact common.RawJSON
	}{
		{"omitted output", nil, nil},
		{"boolean output", common.RawJSON(`false`), common.RawJSON(`false`)},
		{"object-form output", common.RawJSON(`{"type":"string","minLength":2,"description":"result guidance","examples":["sample"]}`), common.RawJSON(`{"type":"string","minLength":2}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newToolDescribeFixture(t, verb)
			f.definition.InputSchema = common.RawJSON(toolDescriptorInputSchemaForTest)
			f.definition.OutputSchema = tc.output
			ctx := t.Context()
			auth := toolInvocationAuth(toolInvocationGrant(verb), nil)
			expectHTTPToolDefinition(t, f)

			// Compact describe strips annotations at schema positions. The field
			// named description and the const object remain valid application data.
			got, err := f.service.DescribeTool(ctx, auth, f.snapshot.Revision.ToolId, api.ToolSchemaDetailCompact)
			require.NoError(t, err)
			require.NoError(t, got.Validate(nil))
			require.Equal(t, api.ToolSchemaDetailCompact, got.Schema)
			require.Equal(t, f.snapshot.Revision.Revision, got.Revision)
			require.JSONEq(t, compactToolDescriptorInputSchemaForTest, string(got.InputSchema))
			require.Contains(t, string(got.InputSchema), "9007199254740993")
			if tc.compact == nil {
				require.Empty(t, got.OutputSchema)
			} else {
				require.JSONEq(t, string(tc.compact), string(got.OutputSchema))
			}

			// The same captured definition still returns the original schemas
			// when the caller explicitly requests full detail.
			expectHTTPToolDefinition(t, f)
			full, err := f.service.DescribeTool(ctx, auth, f.snapshot.Revision.ToolId, api.ToolSchemaDetailFull)
			require.NoError(t, err)
			require.Equal(t, api.ToolSchemaDetailFull, full.Schema)
			require.Equal(t, f.definition.InputSchema, full.InputSchema)
			require.Equal(t, tc.output, full.OutputSchema)
		})
	}
}

// TestDescribeToolUnavailableWithoutSchemas checks that a disabled connection
// can still have an authorized standalone descriptor without schema detail.
func TestDescribeToolUnavailableWithoutSchemas(t *testing.T) {
	const verb = "tool:contacts.lookup"
	f := newToolDescribeFixture(t, verb)
	f.snapshot.ToolSetId, f.snapshot.ToolSetName = apid.Nil, ""
	f.snapshot.Revision.SourceGeneration = nil
	f.snapshot.Connection.HealthState = ""
	f.definition.OutputSchema = common.RawJSON(`true`)
	expectHTTPToolDefinition(t, f)

	// The lifecycle state is enough for readiness without connector decryption.
	got, err := f.service.DescribeTool(t.Context(), toolInvocationAuth(toolInvocationGrant(verb), nil),
		f.snapshot.Revision.ToolId, api.ToolSchemaDetailNone)
	require.NoError(t, err)
	require.NoError(t, got.Validate(nil))
	require.Nil(t, got.ToolSet)
	require.Nil(t, got.ConnectionHealth)
	require.Nil(t, got.Hints)
	require.Equal(t, api.ToolReadiness{
		State: api.ToolReadinessStateUnavailable, Reason: "CONNECTION_UNAVAILABLE",
		Message: "The Tool connection is not configured.",
	}, got.Readiness)

	// None omits both schema fields, even when the captured definition has both.
	require.Equal(t, api.ToolSchemaDetailNone, got.Schema)
	encoded, err := json.Marshal(got)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"inputSchema"`)
	require.NotContains(t, string(encoded), `"outputSchema"`)
}

// TestDescribeToolUnsupportedConnector reports unavailable without inspecting
// configuration when the pinned connector has no supported HTTP auth method.
func TestDescribeToolUnsupportedConnector(t *testing.T) {
	const verb = "tool:contacts.lookup"
	f := newToolDescribeFixture(t, verb)
	f.snapshot.Connection.State = database.ConnectionStateConfigured
	f.expectCapturedDefinition()
	ctx := t.Context()
	f.encrypt.EXPECT().DecryptString(ctx, f.snapshot.Connector.EncryptedDefinition).
		Return(`{"description":"The connector has no HTTP authentication capability."}`, nil)

	// The raw connector definition stays private even for an authorized caller.
	got, err := f.service.DescribeTool(ctx, toolInvocationAuth(toolInvocationGrant(verb), nil),
		f.snapshot.Revision.ToolId, api.ToolSchemaDetailNone)
	require.NoError(t, err)
	require.Equal(t, api.ToolReadiness{
		State: api.ToolReadinessStateUnavailable, Reason: "UNSUPPORTED_CAPABILITY",
		Message: "The Tool connection does not support HTTP requests.",
	}, got.Readiness)
}

// TestToolDescriptorDescription bounds multiline authored prose without
// splitting a Unicode character at the length limit.
func TestToolDescriptorDescription(t *testing.T) {
	const prefix = "Look up "
	allowed := strings.Repeat("界", maxToolDescriptorDescriptionRunes-len(prefix))
	got := toolDescriptorDescription("\tLook\nup " + allowed + "界\nextra line")
	require.Equal(t, prefix+allowed, got)
}

// TestDescribeToolDenial checks that discovery uses the same per-alias
// actor/JWT intersection as invocation, independent of proxy authority.
func TestDescribeToolDenial(t *testing.T) {
	const read, lookup = "tool:contacts.read", "tool:contacts.lookup"
	for _, test := range []struct {
		name, actor, token string
	}{
		{"different aliases", read, lookup},
		{"proxy-only grant", "proxy", "proxy"},
		{"proxy-only JWT", read, "proxy"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newToolDescribeFixture(t, read, lookup)
			f.snapshot.Connection.State = database.ConnectionStateConfigured
			f.expectCapturedDefinition()
			auth := toolInvocationAuth(toolInvocationGrant(test.actor), toolInvocationGrant(test.token))

			// Denial has the same result as a missing Tool and skips readiness checks.
			got, err := f.service.DescribeTool(t.Context(), auth, f.snapshot.Revision.ToolId, api.ToolSchemaDetailFull)
			require.ErrorIs(t, err, ErrNotFound)
			require.Nil(t, got)
		})
	}
}

// TestDescribeToolRejectsUnsupportedSchemaDetails checks input validation
// before loading a Tool or interpreting any stored schema.
func TestDescribeToolRejectsUnsupportedSchemaDetails(t *testing.T) {
	for _, detail := range []api.ToolSchemaDetail{"Compact", "unrecognized"} {
		t.Run(string(detail), func(t *testing.T) {
			f := newToolDescribeFixture(t, "tool:read")
			auth := toolInvocationAuth(toolInvocationGrant("tool:read"), nil)

			// Strict mock expectations catch any read for an unsupported detail.
			got, err := f.service.DescribeTool(t.Context(), auth, f.snapshot.Revision.ToolId, detail)
			require.ErrorIs(t, err, ErrInvalidArgument)
			require.Nil(t, got)
		})
	}
}
