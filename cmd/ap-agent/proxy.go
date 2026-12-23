package main

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/rmorlok/authproxy/internal/cli/rawproxy"
	connectionschema "github.com/rmorlok/authproxy/internal/schema/resources/connection"
	"github.com/spf13/cobra"
)

// newProxyCommand exposes the existing raw connection relay with the agent's
// host-supplied JWT. AuthProxy checks connections:proxy for each forwarded
// request, including requests made through the one-shot child process.
func newProxyCommand(getenv func(string) string) *cobra.Command {
	var connectionID, upstreamBase, ip string
	var port int
	cmd := &cobra.Command{
		Use:   "proxy --connection <id> [--upstream-base <url>] [curl|wget <args>]",
		Short: "Stream HTTP requests through a permitted connection",
		Long: `Stream HTTP through a connection's raw proxy endpoint using the host's JWT.

Start a listener, for example:
  ap-agent proxy --connection cxn_01example0000001 --upstream-base https://api.example.com

Or run curl or wget through an ephemeral listener:
  ap-agent proxy --connection cxn_01example0000001 curl https://api.example.com/v1/events

Put all ap-agent flags before curl or wget. AuthProxy checks connections:proxy
on every forwarded request. One-shot mode passes through the child's stdout,
stderr and exit status.`,
	}
	cmd.Flags().StringVar(&connectionID, "connection", "", "Connection ID to proxy through (cxn_…)")
	cmd.Flags().StringVar(&upstreamBase, "upstream-base", "", "Optional upstream base URL; inbound path and query are appended")
	cmd.Flags().StringVar(&ip, "ip", "127.0.0.1", "IP to listen on (long-running mode)")
	cmd.Flags().IntVar(&port, "port", 9999, "Port to listen on (long-running mode)")
	_ = cmd.MarkFlagRequired("connection")
	// The child tool's flags must reach it without Cobra interpreting them.
	cmd.Flags().SetInterspersed(false)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := connectionschema.ValidateID(connectionID); err != nil || strings.ContainsAny(connectionID, `/\`) {
			return errors.New("a valid connection ID is required")
		}
		var base *url.URL
		if upstreamBase != "" {
			var err error
			base, err = rawproxy.ParseUpstreamBase(upstreamBase)
			if err != nil || base.Host == "" {
				return errors.New("--upstream-base must be an absolute HTTP or HTTPS URL with a host")
			}
		}
		if len(args) == 0 {
			if net.ParseIP(ip) == nil {
				return errors.New("--ip must be a valid IP address")
			}
			if port < 1 || port > 65535 {
				return errors.New("--port must be between 1 and 65535")
			}
		} else if args[0] != "curl" && args[0] != "wget" {
			return errors.New("only curl and wget are supported as one-shot proxy commands")
		}

		serviceURL, _, err := loadAgentCredentials(getenv)
		if err != nil {
			return err
		}
		proxy := rawproxy.Options{
			APIURL:       serviceURL,
			ConnectionID: connectionID,
			UpstreamBase: base,
			Authorize: func(req *http.Request) error {
				// Keep the validated service URL fixed for this listener,
				// but reload credentials so token file rotations take effect.
				signer, err := loadAgentSigner(getenv)
				if err != nil {
					return err
				}
				signer.SignAuthHeader(req)
				return nil
			},
		}
		if len(args) != 0 {
			proxy.ChildEnv = proxyChildEnv()
			return proxy.RunExec(
				cmd.Context(),
				args[0],  // tool (curl/wget)
				args[1:], // toolArgs
				cmd.InOrStdin(),
				cmd.OutOrStdout(),
				cmd.ErrOrStderr(),
			)
		}

		err = proxy.RunListener(cmd.Context(), ip, port)
		if cmd.Context().Err() != nil && errors.Is(err, cmd.Context().Err()) {
			// Stopping a long-running listener is a normal termination.
			return nil
		}
		return err
	}
	return cmd
}

// proxyChildEnv passes ordinary environment settings to curl or wget without
// handing the child the agent bearer token or its configured file location.
func proxyChildEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(key, "AUTHPROXY_TOKEN") ||
			strings.EqualFold(key, "AUTHPROXY_TOKEN_FILE")
	})
}
