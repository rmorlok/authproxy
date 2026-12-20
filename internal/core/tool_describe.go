package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
)

// maxToolDescriptorDescriptionRunes bounds the authored description shown to agents.
const maxToolDescriptorDescriptionRunes = 512

// DescribeTool returns usage metadata for the same captured revision and
// connection that passed invocation authorization. It supports none, compact,
// or full schemas, with full as the default. Full descriptions may include
// bounded usage guidance and argument examples from the authorized Tool.
// Missing Tools and Tools without a matching invocation grant return ErrNotFound.
func (s *service) DescribeTool(
	ctx context.Context,
	ra *authcore.RequestAuth,
	id apid.ID,
	detail api.ToolSchemaDetail,
) (*api.ToolDescriptor, error) {
	if ctx == nil {
		return nil, fmt.Errorf("%w: tool descriptor context is required", ErrInvalidArgument)
	}
	if detail == "" {
		detail = api.ToolSchemaDetailFull
	}

	switch detail {
	case api.ToolSchemaDetailNone,
		api.ToolSchemaDetailCompact,
		api.ToolSchemaDetailFull:
	default:
		return nil, fmt.Errorf("%w: tool descriptor schema detail must be none, compact, or full", ErrInvalidArgument)
	}

	authorized, err := s.authorizeToolInvocation(ctx, ra, id, nil)
	if err != nil {
		return nil, err
	}
	descriptor, err := s.projectToolDescriptor(ctx, authorized, detail)
	if err != nil || detail != api.ToolSchemaDetailFull {
		return descriptor, err
	}

	// Optional display annotations must never prevent discovery of the Tool.
	// Read only the fields captured with the authorized revision, and leave them
	// out of the shared projection so search pages stay focused on finding Tools.
	snapshot := authorized.snapshot
	if usage := snapshot.ToolUsage; len(usage) <= toolschema.MaxUsageAnnotationBytes && utf8.ValidString(usage) {
		descriptor.Usage = strings.TrimSpace(usage)
	}
	if text := snapshot.ToolExamples; len(text) != 0 && len(text) <= toolschema.MaxExamplesAnnotationBytes && utf8.ValidString(text) {
		examples := common.RawJSON(text)
		if api.ValidateToolDescriptorExamples(examples) == nil {
			descriptor.Examples = examples
		}
	}
	return descriptor, nil
}

// projectToolDescriptor constructs usage metadata and evaluates readiness from
// a single authorized capture. Describe and search share this projection.
// The caller has already validated the requested schema detail.
func (s *service) projectToolDescriptor(
	ctx context.Context,
	authorized *authorizedToolInvocation,
	detail api.ToolSchemaDetail,
) (*api.ToolDescriptor, error) {
	readiness, err := s.toolDescriptorReadiness(ctx, authorized)
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, contextErr
	}
	if err != nil {
		return nil, err
	}

	snapshot, definition := authorized.snapshot, &authorized.definition
	descriptor := api.NewToolDescriptor()
	descriptor.ToolID = snapshot.Revision.ToolId.String()
	descriptor.Revision = snapshot.Revision.Revision
	descriptor.Name = string(snapshot.ToolName)
	descriptor.Description = toolDescriptorDescription(definition.Description)
	descriptor.Connection = api.ToolConnectionIdentity{
		ID:   snapshot.Connection.Id.String(),
		Name: string(snapshot.Connection.Name),
	}
	if generation := snapshot.Revision.SourceGeneration; generation != nil {
		descriptor.ToolSet = &api.ToolSetIdentity{
			ID:         snapshot.ToolSetId.String(),
			Name:       string(snapshot.ToolSetName),
			Generation: *generation,
		}
	}

	descriptor.Readiness = readiness
	health := connectionschema.ConnectionHealthState(snapshot.Connection.HealthState)
	if connectionschema.IsValidConnectionHealthState(health) {
		descriptor.ConnectionHealth = &connectionschema.ConnectionHealthStatus{
			State: health,
		}
	}
	descriptor.Hints = toolDescriptorHints(definition.Hints)
	descriptor.Schema = detail
	switch detail {
	case api.ToolSchemaDetailFull:
		descriptor.InputSchema = slices.Clone(definition.InputSchema)
		descriptor.OutputSchema = slices.Clone(definition.OutputSchema)
	case api.ToolSchemaDetailCompact:
		descriptor.InputSchema, err = toolschema.CompactSchema(definition.InputSchema)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to compact tool input schema: %w", errToolDefinitionLoad, err)
		}

		if len(definition.OutputSchema) != 0 {
			descriptor.OutputSchema, err = toolschema.CompactSchema(definition.OutputSchema)
			if err != nil {
				return nil, fmt.Errorf("%w: failed to compact tool output schema: %w", errToolDefinitionLoad, err)
			}
		}
	}

	return descriptor, nil
}

// toolDescriptorReadiness checks only conditions known from the authorized
// capture, with the same configured-connection and connector checks used
// before invocation. It does not load credentials, configuration, or a client.
func (s *service) toolDescriptorReadiness(
	ctx context.Context,
	authorized *authorizedToolInvocation,
) (api.ToolReadiness, error) {
	definition := &authorized.definition
	if (definition.ProxyHTTP == nil) == (definition.Javascript == nil) {
		return api.ToolReadiness{
			State:   api.ToolReadinessStateUnavailable,
			Reason:  "UNSUPPORTED_CAPABILITY",
			Message: "The Tool executor is not supported.",
		}, nil
	}

	_, err := s.loadToolHTTPConnector(ctx, authorized.snapshot)
	switch {
	case err == nil:
		return api.ToolReadiness{State: api.ToolReadinessStateReady}, nil
	case errors.Is(err, errToolConnectionUnavailable):
		return api.ToolReadiness{
			State:   api.ToolReadinessStateUnavailable,
			Reason:  "CONNECTION_UNAVAILABLE",
			Message: "The Tool connection is not configured.",
		}, nil
	case errors.Is(err, ErrProxyNotImplemented):
		return api.ToolReadiness{
			State:   api.ToolReadinessStateUnavailable,
			Reason:  "UNSUPPORTED_CAPABILITY",
			Message: "The Tool connection does not support HTTP requests.",
		}, nil
	default:
		return api.ToolReadiness{}, err
	}
}

// toolDescriptorDescription returns a single line of bounded, rune-safe prose.
func toolDescriptorDescription(description string) string {
	line := strings.Join(strings.Fields(description), " ")
	runes := 0
	for offset := range line {
		if runes == maxToolDescriptorDescriptionRunes {
			return strings.TrimSpace(line[:offset])
		}
		runes++
	}
	return line
}

// toolDescriptorHints copies authored hints, retaining explicit false claims and
// attributing each one to the administrator who supplied the definition.
func toolDescriptorHints(hints *toolschema.BehavioralHints) *api.ToolDescriptorHints {
	if hints == nil {
		return nil
	}

	hint := func(value *bool) *api.ToolHint {
		if value == nil {
			return nil
		}
		return &api.ToolHint{
			Value:      *value,
			Provenance: api.ToolHintProvenanceAdministrator,
		}
	}

	return &api.ToolDescriptorHints{
		ReadOnly:    hint(hints.ReadOnly),
		Destructive: hint(hints.Destructive),
		Idempotent:  hint(hints.Idempotent),
	}
}
