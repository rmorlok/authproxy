package openapi

import schemaapi "github.com/rmorlok/authproxy/internal/schema/api"

// ToolDescriptorJson documents the authorized usage projection returned by Tool
// describe. It embeds the runtime contract and overrides only opaque JSON fields
// so Swagger describes their JSON values instead of RawJSON's byte storage.
type ToolDescriptorJson struct {
	schemaapi.ToolDescriptor `json:",inline" yaml:",inline"`

	// InputSchema is a JSON Schema 2020-12 object. Its root declares type object
	// for the Tool's arguments when schema detail is full.
	InputSchema map[string]interface{} `json:"inputSchema,omitempty" yaml:"inputSchema,omitempty"`

	// OutputSchema is a JSON Schema 2020-12 object or boolean, included with full
	// detail when defined. Swagger 2 cannot express this union,
	// so its documentation type is unconstrained.
	OutputSchema interface{} `json:"outputSchema,omitempty" yaml:"outputSchema,omitempty"`

	// Examples is an array of argument objects, available only with full detail.
	// Each object may contain arbitrary nested JSON values.
	Examples []map[string]interface{} `json:"examples,omitempty" yaml:"examples,omitempty"`
}
