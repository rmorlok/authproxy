package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/rmorlok/authproxy/internal/schema/api"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/spf13/cobra"
)

// newConnectionsCommand registers connection discovery with one bounded page
// per call. Callers can pass the response continuation back unchanged.
func newConnectionsCommand(getenv func(string) string) *cobra.Command {
	group := &cobra.Command{Use: "connections", Short: "Discover permitted connections"}
	var limit int
	var continuation string

	list := &cobra.Command{
		Use:   "list",
		Short: "List one page of permitted connections",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			query := api.AgentConnectionListQuery{Limit: &limit, Continue: continuation}
			if err := query.Validate(); err != nil {
				return err
			}
			params := url.Values{"limit": {strconv.Itoa(limit)}}
			if query.Continue != "" {
				params.Set("continue", query.Continue)
			}
			return getAndPrint(cmd, getenv, "agent/connections", params, func(page *api.AgentConnectionList) error {
				if len(page.Items) > limit {
					return errors.New("unexpected connection page size")
				}
				return page.Validate()
			})
		},
	}

	list.Flags().IntVar(&limit, "limit", api.DefaultAgentConnectionListLimit, "Page size (1–100)")
	list.Flags().StringVar(&continuation, "continue", "", "Continuation from the preceding page")

	group.AddCommand(list)

	return group
}

// newToolsCommand registers the read-only Tool discovery commands.
func newToolsCommand(getenv func(string) string) *cobra.Command {
	group := &cobra.Command{Use: "tools", Short: "Discover permitted Tools"}
	group.AddCommand(newToolSearchCommand(getenv), newToolDescribeCommand(getenv))
	return group
}

// newToolSearchCommand binds the public search filters and defaults schema
// detail to compact for agent CLI callers.
func newToolSearchCommand(getenv func(string) string) *cobra.Command {
	var query api.ToolSearchQuery
	var limit int
	var detail, orderBy string
	search := &cobra.Command{
		Use:   "search [query]",
		Short: "Search one page of permitted Tools",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := query
			if len(args) != 0 {
				request.Query = args[0]
			}
			request.Limit = &limit
			request.Schema = api.ToolSchemaDetail(detail)
			if !validSchemaDetail(request.Schema) {
				return errors.New("schema must be none, compact, or full")
			}
			if cmd.Flags().Changed("order-by") {
				request.OrderBy = &orderBy
			}
			if err := request.Validate(); err != nil {
				return err
			}
			return getAndPrint(cmd, getenv, "agent/tools", toolSearchParams(request), func(page *api.ToolDescriptorList) error {
				if len(page.Items) > limit {
					return errors.New("unexpected Tool page size")
				}
				for _, item := range page.Items {
					if item.Schema != request.Schema {
						return errors.New("unexpected Tool schema detail")
					}
				}
				return page.Validate()
			})
		},
	}

	search.Flags().IntVar(&limit, "limit", api.DefaultToolSearchLimit, "Page size (1–100)")
	search.Flags().StringVar(&detail, "schema", string(api.ToolSchemaDetailCompact), "Schema detail (none, compact, full)")
	search.Flags().StringVar(&query.LabelSelector, "label-selector", "", "Select Tools by label")
	search.Flags().StringVar(&query.ToolSetID, "tool-set-id", "", "Select Tools from an installed ToolSet")
	search.Flags().StringVar(&orderBy, "order-by", "", "Sort by id, created_at, updated_at, or relevance with optional asc or desc")
	search.Flags().BoolVar(&query.IncludeUnavailable, "include-unavailable", false, "Include permitted unavailable Tools")
	search.Flags().StringVar(&query.Continue, "continue", "", "Continuation from the preceding page")

	return search
}

// toolSearchParams encodes the selected filters, carrying opaque continuation
// text without interpreting it. request has a validated, explicit limit.
func toolSearchParams(request api.ToolSearchQuery) url.Values {
	params := url.Values{"limit": {strconv.Itoa(*request.Limit)}, "schema": {string(request.Schema)}}
	for key, value := range map[string]string{
		"query": request.Query, "labelSelector": request.LabelSelector,
		"toolSetId": request.ToolSetID, "continue": request.Continue,
	} {
		if value != "" {
			params.Set(key, value)
		}
	}
	if request.OrderBy != nil {
		params.Set("orderBy", *request.OrderBy)
	}
	if request.IncludeUnavailable {
		params.Set("includeUnavailable", "true")
	}
	return params
}

// newToolDescribeCommand reads a single permitted Tool descriptor by immutable
// ID. The response must refer to the same Tool requested by the caller.
func newToolDescribeCommand(getenv func(string) string) *cobra.Command {
	var detail string
	describe := &cobra.Command{
		Use:   "describe <tool-id>",
		Short: "Describe one permitted Tool",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if err := toolschema.ValidateID(id); err != nil || strings.ContainsAny(id, `/\`) {
				return errors.New("a valid Tool ID is required")
			}
			if !validSchemaDetail(api.ToolSchemaDetail(detail)) {
				return errors.New("schema must be none, compact, or full")
			}
			return getAndPrint(cmd, getenv, "agent/tools/"+url.PathEscape(id), url.Values{"schema": {detail}}, func(got *api.ToolDescriptor) error {
				if got.ToolID != id {
					return errors.New("unexpected Tool ID")
				}
				if got.Schema != api.ToolSchemaDetail(detail) {
					return errors.New("unexpected Tool schema detail")
				}
				return got.Validate(nil)
			})
		},
	}
	describe.Flags().StringVar(&detail, "schema", string(api.ToolSchemaDetailFull), "Schema detail (none, compact, full)")
	return describe
}

// validSchemaDetail recognizes the three explicit discovery schema modes.
func validSchemaDetail(detail api.ToolSchemaDetail) bool {
	switch detail {
	case api.ToolSchemaDetailNone, api.ToolSchemaDetailCompact, api.ToolSchemaDetailFull:
		return true
	default:
		return false
	}
}

// getAndPrint loads credentials for this command, performs one authenticated
// GET, and validates the typed response before writing it to stdout. Invalid
// responses yield a safe diagnostic without printing their contents.
func getAndPrint[T any](cmd *cobra.Command, getenv func(string) string, path string, query url.Values, validate func(*T) error) error {
	client, err := loadClient(getenv)
	if err != nil {
		return err
	}
	data, _, err := client.Request(cmd.Context(), http.MethodGet, path, query, nil)
	if err != nil {
		return &discoveryError{cause: err}
	}
	var result T
	if err := json.Unmarshal(data, &result); err != nil || validate(&result) != nil {
		return &discoveryError{cause: errors.New("invalid discovery response")}
	}
	// Marshal the typed DTO so unrelated response fields stay out of stdout.
	// Raw schema and example values retain JSON number precision.
	encoded, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return errors.New("cannot encode discovery result")
	}
	encoded = append(encoded, '\n')
	n, err := cmd.OutOrStdout().Write(encoded)
	if err != nil {
		return errors.New("cannot write discovery result")
	}
	if n != len(encoded) {
		return io.ErrShortWrite
	}
	return nil
}
