package main

import (
	"testing"

	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/require"
)

func TestResourceListCommandsExposeExactNameFilter(t *testing.T) {
	connectionCommand := cmdListConnections()
	require.NotNil(t, connectionCommand.Flags().Lookup("name"))
	connectorCommand := cmdListConnectors()
	require.NotNil(t, connectorCommand.Flags().Lookup("name"))

	connectionRequest := resty.New().R()
	setConnectionListQuery(connectionRequest, "production-crm", "configured", "updated_at desc", "cursor-1")
	require.Equal(t, "production-crm", connectionRequest.QueryParam.Get("name"))
	require.Equal(t, "configured", connectionRequest.QueryParam.Get("state"))
	require.Equal(t, "cursor-1", connectionRequest.QueryParam.Get("continue"))
	require.Empty(t, connectionRequest.QueryParam.Get("cursor"))

	// The release and lifecycle filters must travel as separate parameters.
	require.NotNil(t, connectorCommand.Flags().Lookup("connector-state"))
	connectorRequest := resty.New().R()
	setConnectorListQuery(connectorRequest, "salesforce", "primary", "active", "crm", "name asc", "cursor-2")
	require.Equal(t, "salesforce", connectorRequest.QueryParam.Get("name"))
	require.Equal(t, "crm", connectorRequest.QueryParam.Get("type"))
	require.Equal(t, "primary", connectorRequest.QueryParam.Get("state"))
	require.Equal(t, "active", connectorRequest.QueryParam.Get("connectorState"))
	require.Equal(t, "cursor-2", connectorRequest.QueryParam.Get("continue"))
	require.Empty(t, connectorRequest.QueryParam.Get("cursor"))
}
