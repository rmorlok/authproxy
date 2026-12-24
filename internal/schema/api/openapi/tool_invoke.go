package openapi

import schemaapi "github.com/rmorlok/authproxy/internal/schema/api"

// ToolInvokeTargetJson documents an immutable Tool ID as an action target. The
// ID must also match the request path.
type ToolInvokeTargetJson struct {
	APIVersion string `json:"apiVersion" binding:"required" enums:"authproxy.net/v1alpha1" example:"authproxy.net/v1alpha1"`
	Kind       string `json:"kind" binding:"required" enums:"Tool" example:"Tool"`
	ID         string `json:"id" binding:"required" example:"tol_01example0000001"`
}

// ToolInvokeMetadataJson documents the target metadata of a Tool invocation.
// Invocation targets support ID references only.
type ToolInvokeMetadataJson struct {
	Target ToolInvokeTargetJson `json:"target" binding:"required"`
}

// ToolInvokeEnvelopeJson captures the version and action identity shared by
// invocation requests and responses.
type ToolInvokeEnvelopeJson struct {
	APIVersion string                 `json:"apiVersion" binding:"required" enums:"authproxy.net/v1alpha1" example:"authproxy.net/v1alpha1"`
	Kind       string                 `json:"kind" binding:"required" enums:"ToolInvoke" example:"ToolInvoke"`
	Metadata   ToolInvokeMetadataJson `json:"metadata" binding:"required"`
}

// ToolInvokeSpecJson documents the caller's optional revision precondition and
// object arguments with arbitrary nested JSON values.
type ToolInvokeSpecJson struct {
	Arguments map[string]interface{} `json:"arguments" yaml:"arguments" binding:"required"`
	// ExpectedRevision is an optional positive precondition for admission.
	ExpectedRevision *uint64 `json:"expectedRevision,omitempty" yaml:"expectedRevision,omitempty" minimum:"1" example:"7"`
}

// ToolInvokeRequestJson documents the invocation action body. Status belongs
// only to the server's response.
type ToolInvokeRequestJson struct {
	ToolInvokeEnvelopeJson
	Spec ToolInvokeSpecJson `json:"spec" binding:"required"`
}

// ToolResourceContentJson documents an embedded resource with either text or
// base64 blob data and optional opaque provider metadata.
type ToolResourceContentJson struct {
	URI      string                 `json:"uri" yaml:"uri" binding:"required"`
	MIMEType string                 `json:"mimeType,omitempty" yaml:"mimeType,omitempty"`
	Text     *string                `json:"text,omitempty" yaml:"text,omitempty"`
	Blob     *string                `json:"blob,omitempty" yaml:"blob,omitempty" format:"byte"`
	Provider map[string]interface{} `json:"provider,omitempty" yaml:"provider,omitempty"`
}

// ToolContentBlockJson documents one ordered content item. Swagger 2 cannot
// express the full union, so the type discriminator identifies which payload
// fields apply to text, image, audio, resource_link, or resource content.
type ToolContentBlockJson struct {
	Type        schemaapi.ToolContentType         `json:"type" yaml:"type" binding:"required" enums:"text,image,audio,resource_link,resource"`
	Text        *string                           `json:"text,omitempty" yaml:"text,omitempty"`
	Data        *string                           `json:"data,omitempty" yaml:"data,omitempty" format:"byte"`
	MIMEType    string                            `json:"mimeType,omitempty" yaml:"mimeType,omitempty"`
	URI         string                            `json:"uri,omitempty" yaml:"uri,omitempty"`
	Name        *string                           `json:"name,omitempty" yaml:"name,omitempty"`
	Title       string                            `json:"title,omitempty" yaml:"title,omitempty"`
	Description string                            `json:"description,omitempty" yaml:"description,omitempty"`
	Size        *int64                            `json:"size,omitempty" yaml:"size,omitempty"`
	Icons       []schemaapi.ToolContentIcon       `json:"icons,omitempty" yaml:"icons,omitempty"`
	Resource    *ToolResourceContentJson          `json:"resource,omitempty" yaml:"resource,omitempty"`
	Annotations *schemaapi.ToolContentAnnotations `json:"annotations,omitempty" yaml:"annotations,omitempty"`
	Provider    map[string]interface{}            `json:"provider,omitempty" yaml:"provider,omitempty"`
}

// ToolResultErrorJson documents a public invocation failure. Details may be any
// JSON value, for which Swagger 2 uses an unconstrained type.
type ToolResultErrorJson struct {
	Code           string                       `json:"code" yaml:"code" binding:"required"`
	Message        string                       `json:"message" yaml:"message" binding:"required"`
	Details        interface{}                  `json:"details,omitempty" yaml:"details,omitempty"`
	Retryable      bool                         `json:"retryable" yaml:"retryable" binding:"required"`
	ExecutionState schemaapi.ToolExecutionState `json:"executionState" yaml:"executionState" binding:"required" enums:"notStarted,mayHaveExecuted,completed"`
}

// ToolResultJson documents a complete rich Tool outcome, retaining ordered
// content items and safe metadata. StructuredContent is arbitrary JSON.
type ToolResultJson struct {
	ToolID            string                       `json:"toolId" yaml:"toolId" binding:"required"`
	Revision          uint64                       `json:"revision" yaml:"revision" binding:"required" minimum:"1"`
	InvocationID      string                       `json:"invocationId" yaml:"invocationId" binding:"required"`
	IsError           bool                         `json:"isError" yaml:"isError" binding:"required"`
	StructuredContent interface{}                  `json:"structuredContent,omitempty" yaml:"structuredContent,omitempty"`
	Content           []ToolContentBlockJson       `json:"content" yaml:"content" binding:"required"`
	Metadata          schemaapi.ToolResultMetadata `json:"metadata" yaml:"metadata" binding:"required"`
	Error             *ToolResultErrorJson         `json:"error,omitempty" yaml:"error,omitempty"`
	Provider          map[string]interface{}       `json:"provider,omitempty" yaml:"provider,omitempty"`
}

// ToolInvokeStatusJson documents a completed invocation result, including a
// Tool-level error when the request was admitted and can return a result.
type ToolInvokeStatusJson struct {
	Result ToolResultJson `json:"result" binding:"required"`
}

// ToolInvokeResponseJson documents the response to one invocation. The empty
// spec follows the action envelope without echoing caller arguments.
type ToolInvokeResponseJson struct {
	ToolInvokeEnvelopeJson
	Spec   struct{}             `json:"spec" binding:"required"`
	Status ToolInvokeStatusJson `json:"status" binding:"required"`
}
