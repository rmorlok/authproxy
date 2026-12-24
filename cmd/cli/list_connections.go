package main

import (
	"errors"
	"fmt"

	"github.com/go-resty/resty/v2"
	"github.com/rmorlok/authproxy/cmd/cli/config"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	"github.com/spf13/cobra"
)

func cmdListConnections() *cobra.Command {
	var (
		resolver *config.Resolver
		out      Output[connectionschema.Connection]

		name  string
		state string
		order string
	)

	cmd := &cobra.Command{
		Use:   "connections",
		Short: "List connections ",
		RunE: func(cmd *cobra.Command, args []string) error {
			signer, err := resolver.ResolveSigner()
			if err != nil {
				return err
			}

			apiUrl, err := resolver.ResolveApiUrl()
			if err != nil {
				return err
			}

			if apiUrl == "" {
				return errors.New("api url not specified")
			}

			connectionsUrl := fmt.Sprintf("%s/api/v1/connections", apiUrl)

			client := resty.New()

			var response schemaapi.ListConnectionResponseJson
			var apiErr httperr.ErrorResponse
			var resp *resty.Response

			req := signer.SignRestyRequest(client.R()).
				SetResult(&response).
				SetError(&apiErr)

			setConnectionListQuery(req, name, state, order, "")

			resp, err = req.Get(connectionsUrl)

			if err != nil {
				return err
			} else if resp.IsError() {
				return out.ErrorResponse(resp)
			}

			defer out.Done()
			out.EmitAll(response.Items)

			for response.Metadata.Continue != "" && !out.ShouldStop() {
				cursor := response.Metadata.Continue
				response = schemaapi.ListConnectionResponseJson{}
				req = signer.SignRestyRequest(client.R()).
					SetResult(&response).
					SetError(&apiErr)
				setConnectionListQuery(req, name, state, order, cursor)
				resp, err = req.Get(connectionsUrl)
				if err != nil {
					return err
				} else if resp.IsError() {
					return errors.New(apiErr.Error)
				}
				out.EmitAll(response.Items)
			}

			return nil
		},
	}

	resolver = config.WithConfigParams(cmd)
	out = OutputMultiple[connectionschema.Connection](cmd)

	cmd.Flags().StringVar(&name, "name", "", "Only show connections with this exact name")
	cmd.Flags().StringVar(&state, "state", "", "Only show connections in the specified state")
	cmd.Flags().StringVar(&order, "order", "", "Order records by the specified field. Should be of the form \"field DESC|ASC\".")

	return cmd
}

func setConnectionListQuery(req *resty.Request, name, state, order, continueToken string) {
	if name != "" {
		req.SetQueryParam("name", name)
	}
	if state != "" {
		req.SetQueryParam("state", state)
	}
	if order != "" {
		req.SetQueryParam("orderBy", order)
	}
	if continueToken != "" {
		req.SetQueryParam("continue", continueToken)
	}
}
