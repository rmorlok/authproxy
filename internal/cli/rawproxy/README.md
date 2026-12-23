# CLI connection proxy

This package implements the connection-scoped streaming proxy used by the CLI.
It forwards incoming HTTP requests through the AuthProxy service's
`/api/v1/connections/{id}/_proxyRaw` endpoint, preserving the method, upload
stream, response stream, and applicable headers. AuthProxy applies the selected
connection's credentials and checks the caller's proxy permissions.

The caller supplies the API URL, connection ID, and an authorization callback
that attaches the AuthProxy JWT. For example, a signed CLI caller can use its
existing signer's `SignAuthHeader` method.

```go
base, err := rawproxy.ParseUpstreamBase("https://api.example.test")
// Handle err before constructing the proxy.
proxy := rawproxy.Options{
    APIURL:       "http://localhost:8081",
    ConnectionID: "cxn_01example0000001",
    UpstreamBase: base,
    Authorize: func(req *http.Request) error {
        signer.SignAuthHeader(req)
        return nil
    },
    Logger:       log.Default(),
}
err = proxy.RunListener(ctx, "127.0.0.1", 9999)
```

The listener appends the request path and query to the configured upstream
base when the request has no `X-AuthProxy-Upstream-URL` header. Callers can
also construct a relay without a base and supply that header for each request.

`RunExec` starts an ephemeral loopback listener and rewrites the first HTTP(S)
URL in a curl or wget argument list. It forwards the caller's streams to the
child process and returns any child exit error after releasing the listener.
The CLI owns signal handling and selects its process exit code. Long-running
loopback listeners validate Host, Origin, and browser Fetch Metadata. The
one-shot listener accepts caller-supplied Host and Origin headers when
`Sec-Fetch-Site` is absent and applies the full guard when it is present.
`RunExec` adds an exemption for its loopback URL to the child's proxy
environment.
