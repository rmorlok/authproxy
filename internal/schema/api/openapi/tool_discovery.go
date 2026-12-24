package openapi

import schemaapi "github.com/rmorlok/authproxy/internal/schema/api"

// ToolDescriptorJson documents the authorized usage projection returned by Tool
// search and describe. It embeds the runtime contract and overrides only opaque
// JSON fields so Swagger documents their JSON values.
type ToolDescriptorJson struct {
	schemaapi.ToolDescriptor `json:",inline" yaml:",inline"`

	// InputSchema is a JSON Schema 2020-12 object. Its root declares type object
	// for the Tool's arguments when schema detail is compact or full.
	InputSchema map[string]interface{} `json:"inputSchema,omitempty" yaml:"inputSchema,omitempty"`

	// OutputSchema is a JSON Schema 2020-12 object or boolean, included with
	// compact or full detail when defined. Swagger 2 cannot express this union,
	// so its documentation type is unconstrained.
	OutputSchema interface{} `json:"outputSchema,omitempty" yaml:"outputSchema,omitempty"`

	// Examples is an array of argument objects, available only with full detail.
	// Each object may contain arbitrary nested JSON values.
	Examples []map[string]interface{} `json:"examples,omitempty" yaml:"examples,omitempty"`
}

// ListToolDescriptorsResponseJson documents a page of authorized Tool usage
// descriptors with the common opaque continuation metadata.
type ListToolDescriptorsResponseJson struct {
	ResourceListJson
	Items []ToolDescriptorJson `json:"items" binding:"required"`
}

// ListAgentConnectionsResponseJson documents the minimal connection projection
// in the shared list envelope, including its opaque continuation metadata.
type ListAgentConnectionsResponseJson struct {
	ResourceListJson
	Items []schemaapi.AgentConnectionSummary `json:"items" binding:"required"`
}
