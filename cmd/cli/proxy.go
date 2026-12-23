package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/rmorlok/authproxy/cmd/cli/config"
	"github.com/rmorlok/authproxy/internal/cli/rawproxy"
	"github.com/spf13/cobra"
)

// cmdProxy registers the signed connection proxy. The shared relay handles
// streaming requests, listener lifetime, and one-shot child execution.
func cmdProxy() *cobra.Command {
	var (
		resolver     *config.Resolver
		connectionID string
		upstreamBase string
		ip           string
		port         int
	)

	cmd := &cobra.Command{
		Use:   "proxy --connection <id> [--upstream-base <url>] [curl|wget <args>]",
		Short: "Reverse proxy that forwards requests through a connection's /_proxyRaw endpoint",
		Long: `Boots a streaming reverse-proxy through the connection's /_proxyRaw
endpoint. Bodies stream both directions so chunked uploads and SSE
responses pass through without buffering.

Two modes:

  Long-running listener (default):
    ap proxy --connection <id> --upstream-base https://api.example.com
    Listens on --port (default 9999). Each inbound request derives its
    X-AuthProxy-Upstream-URL by appending path+query to --upstream-base,
    or the caller may set the header explicitly (then --upstream-base
    is optional).

  One-shot through curl or wget:
    ap proxy --connection <id> curl https://api.example.com/v1/things -X POST -d @body.json
    ap proxy --connection <id> wget https://api.example.com/files/big.bin -O out.bin
    Boots an ephemeral-port listener, derives --upstream-base from the
    URL's scheme+host, rewrites the URL to point at the listener, and
    shells out to the named tool with every arg after it forwarded
    verbatim. All ap proxy flags must come before the literal
    "curl"/"wget".`,
		// SetInterspersed(false) is what makes the `curl ...` tail
		// work: cobra stops flag parsing at the first positional, so
		// curl's own flags (-X, -d, -H, --config, …) reach us as args
		// without colliding with ours.
		RunE: func(cmd *cobra.Command, args []string) error {
			signer, err := resolver.ResolveSigner()
			if err != nil {
				return err
			}
			apiURL, err := resolver.ResolveApiUrl()
			if err != nil {
				return err
			}
			if apiURL == "" {
				return fmt.Errorf("api URL not configured — set --apiUrl or server.api in ~/.authproxy.yaml")
			}

			var base *url.URL
			if upstreamBase != "" {
				base, err = rawproxy.ParseUpstreamBase(upstreamBase)
				if err != nil {
					return err
				}
			}

			proxy := rawproxy.Options{
				APIURL:       apiURL,
				ConnectionID: connectionID,
				UpstreamBase: base,
				Authorize: func(req *http.Request) error {
					signer.SignAuthHeader(req)
					return nil
				},
				Logger: log.Default(),
			}

			// `curl` / `wget` discriminator: anything after it is the
			// tool's argv, forwarded verbatim.
			if len(args) > 0 {
				switch args[0] {
				case "curl", "wget":
					ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
					defer stop()
					err := proxy.RunExec(ctx, args[0], args[1:], cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
					var childExit *exec.ExitError
					if errors.As(err, &childExit) {
						// The child already owns its diagnostics. Let main propagate
						// the exit code after the shared listener has been released.
						cmd.SilenceErrors = true
						cmd.SilenceUsage = true
					}
					return err
				default:
					return fmt.Errorf("ap proxy: unexpected positional %q (only `curl <args>` or `wget <args>` are supported)", args[0])
				}
			}

			return proxy.RunListener(cmd.Context(), ip, port)
		},
	}

	resolver = config.WithConfigParams(cmd)
	cmd.Flags().StringVar(&connectionID, "connection", "", "Connection ID to proxy through (cxn_…)")
	cmd.Flags().StringVar(&upstreamBase, "upstream-base", "", "Optional upstream base URL; inbound path+query is appended to derive X-AuthProxy-Upstream-URL. In `curl` mode this is auto-derived from the URL when omitted.")
	cmd.Flags().StringVar(&ip, "ip", "127.0.0.1", "IP to listen on (long-running mode)")
	cmd.Flags().IntVar(&port, "port", 9999, "Port to listen on (long-running mode)")
	cmd.MarkFlagRequired("connection")
	// Stop flag parsing at the first non-flag arg so the `curl …` tail
	// reaches RunE untouched.
	cmd.Flags().SetInterspersed(false)
	return cmd
}
