package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/rmorlok/authproxy/internal/apid"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util"
)

// ErrInvalidToolInvocation identifies an invocation action rejected locally.
var ErrInvalidToolInvocation = errors.New("invalid Tool invocation request")

// ErrInvalidToolInvocationResponse identifies a malformed or mismatched response
// to an invocation that may have executed.
var ErrInvalidToolInvocationResponse = errors.New("invalid Tool invocation response")

// InvocationError represents a failure to obtain a validated Tool result.
// Errors from the server's ToolResult remain in the result itself.
type InvocationError struct {
	cause error

	// MayHaveExecuted is true when the client cannot rule out execution. Local
	// validation and the API's pre-execution refusal statuses leave this false.
	// Even a failed request or response read may follow an upstream side effect.
	MayHaveExecuted bool
}

// Error describes the failure without disclosing request or response contents.
func (e *InvocationError) Error() string {
	if e.MayHaveExecuted {
		return fmt.Sprintf("%s (Tool invocation may have executed)", e.cause)
	}
	return e.cause.Error()
}

// Unwrap lets callers inspect the underlying HTTP status or transport failure.
func (e *InvocationError) Unwrap() error { return e.cause }

// InvokeTool submits one invocation of a Tool by immutable ID and returns its
// validated, unwrapped result. A Tool-level error still returns a result. Any
// Go error is an InvocationError and retains the client's knowledge of whether
// execution may have occurred. The request is never retried.
func (c *Client) InvokeTool(
	ctx context.Context,
	id apid.ID,
	spec schemaapi.ToolInvokeSpec,
) (*schemaapi.ToolResult, error) {
	kind := schemaapi.ToolInvokeActionKind
	request := schemaapi.NewToolInvokeRequest(tools.NewToolReference(id), spec)

	if err := request.ValidateRequest(kind); err != nil {
		return nil, &InvocationError{cause: ErrInvalidToolInvocation}
	}

	body, err := json.Marshal(&request)
	if err != nil {
		return nil, &InvocationError{cause: ErrInvalidToolInvocation}
	}
	if err := ctx.Err(); err != nil {
		return nil, &InvocationError{cause: err}
	}

	path := "tools/" + url.PathEscape(id.String()) + "/_invoke"
	data, _, err := c.Request(ctx, http.MethodPost, path, nil, body)
	if err != nil {
		return nil, &InvocationError{
			cause:           err,
			MayHaveExecuted: invocationMayHaveExecuted(err),
		}
	}

	var response schemaapi.ToolInvokeResponse
	if err := util.DecodeJSONStrict(data, &response); err != nil ||
		response.ValidateResponse(kind) != nil {
		return nil, &InvocationError{
			cause:           ErrInvalidToolInvocationResponse,
			MayHaveExecuted: true,
		}
	}

	// A well-formed result for another Tool or revision cannot establish the
	// outcome of this request. Check identity before exposing result content.
	if response.Metadata.Target != request.Metadata.Target ||
		(spec.ExpectedRevision != nil && response.Status.Result.Revision != *spec.ExpectedRevision) {
		return nil, &InvocationError{
			cause:           ErrInvalidToolInvocationResponse,
			MayHaveExecuted: true,
		}
	}

	return &response.Status.Result, nil
}

// invocationMayHaveExecuted distinguishes the invocation API's pre-execution
// refusals from all failures that could occur after admission.
func invocationMayHaveExecuted(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusBadRequest,
			http.StatusUnauthorized,
			http.StatusForbidden,
			http.StatusNotFound,
			http.StatusConflict,
			http.StatusRequestEntityTooLarge:
			return false
		}
	}

	return true
}
