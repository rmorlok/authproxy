package apply

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"reflect"

	"github.com/rmorlok/authproxy/internal/apid"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	apiv1alpha1 "github.com/rmorlok/authproxy/internal/schema/api/v1alpha1"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/util"
)

// MigrateToolSetBinding submits one migration action. Success means the API
// accepted the request and returned a task token for that same action.
func (c *Client) MigrateToolSetBinding(
	ctx context.Context,
	connectionID apid.ID,
	spec schemaapi.ConnectionToolSetGenerationMigrationSpec,
) (*schemaapi.ConnectionToolSetGenerationMigrationAction, error) {
	kind := schemaapi.ConnectionToolSetGenerationMigrationActionKind
	request := schemaapi.ConnectionToolSetGenerationMigrationAction{
		Action: apiv1alpha1.Action[schemaapi.ConnectionToolSetGenerationMigrationSpec, schemaapi.ConnectionToolSetActionStatus]{
			TypeMeta: meta.NewTypeMeta(kind),
			Metadata: apiv1alpha1.ActionMeta{Target: connectionschema.NewConnectionReference(connectionID)},
			Spec:     spec,
		},
	}
	if err := request.ValidateRequest(kind); err != nil {
		return nil, err
	}
	if spec.ToolSetRef.Generation > math.MaxInt64 {
		return nil, fmt.Errorf("ToolSet generation must be a positive signed 64-bit integer")
	}
	body, err := json.Marshal(&request)
	if err != nil {
		return nil, fmt.Errorf("cannot encode ToolSet migration request")
	}

	path := "connections/" + url.PathEscape(connectionID.String()) + "/_migrateToolSetGeneration"
	data, _, err := c.request(ctx, http.MethodPost, path, nil, body)
	if err != nil {
		return nil, err
	}
	var response schemaapi.ConnectionToolSetGenerationMigrationAction
	if err := util.DecodeJSONStrict(data, &response); err != nil || response.ValidateResponse(kind) != nil {
		return nil, fmt.Errorf("invalid ToolSet migration acknowledgment")
	}
	// Check the echo before handing out the token. A response from another
	// action could carry a well-formed token for entirely different work.
	if response.Metadata != request.Metadata || !reflect.DeepEqual(response.Spec, spec) {
		return nil, fmt.Errorf("ToolSet migration acknowledgment does not match the request")
	}
	return &response, nil
}
