package rawproxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// rawProxyEnvelopeHeader is the upstream-URL header consumed by
// /_proxyRaw. Spelled in the API's display form; net/http canonicalises
// on read.
const rawProxyEnvelopeHeader = "X-AuthProxy-Upstream-URL"

// hopByHopHeaders is the RFC 7230 §6.1 list. Stripped both directions so
// connection-scoped framing doesn't leak across the proxy hop.
var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailers":            {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

// Options configures a client-side streaming relay through the AuthProxy raw
// proxy endpoint. The caller validates the connection and endpoint settings.
type Options struct {
	// APIURL is the AuthProxy API base URL, excluding the /api/v1 prefix.
	APIURL string
	// ConnectionID identifies the connection that authenticates the request.
	ConnectionID string
	// UpstreamBase is optional when callers supply an upstream URL header.
	UpstreamBase *url.URL
	// Authorize is required and applies AuthProxy credentials to the request.
	// If credentials cannot be applied, return an error to prevent forwarding.
	Authorize func(*http.Request) error
	// Logger is optional and receives relay status and listener messages.
	Logger *log.Logger
	// ChildEnv optionally selects the environment for one-shot curl or wget.
	// Nil inherits the calling process's environment.
	ChildEnv []string
}

// Handler returns a relay for the configured connection. It streams bodies
// both directions and uses Authorize to apply AuthProxy credentials. If an
// incoming request does not provide an upstream URL header, Handler appends
// its path and query to UpstreamBase.
func (o Options) Handler() http.HandlerFunc {
	rawProxyURL := strings.TrimRight(o.APIURL, "/") + "/api/v1/connections/" + url.PathEscape(o.ConnectionID) + "/_proxyRaw"

	return func(w http.ResponseWriter, req *http.Request) {
		upstream := req.Header.Get(rawProxyEnvelopeHeader)
		if upstream == "" && o.UpstreamBase != nil {
			u := *o.UpstreamBase
			inbound := req.URL
			if strings.HasSuffix(u.Path, "/") && strings.HasPrefix(inbound.Path, "/") {
				u.Path += strings.TrimPrefix(inbound.Path, "/")
			} else {
				u.Path += inbound.Path
			}
			u.RawQuery = inbound.RawQuery
			upstream = u.String()
		}
		if upstream == "" {
			http.Error(w, "ap proxy: no upstream — set "+rawProxyEnvelopeHeader+" on the request or launch with --upstream-base", http.StatusBadGateway)
			return
		}

		outbound, err := http.NewRequestWithContext(req.Context(), req.Method, rawProxyURL, req.Body)
		if err != nil {
			http.Error(w, fmt.Sprintf("ap proxy: build outbound request: %s", err), http.StatusInternalServerError)
			return
		}

		// Copy inbound headers (minus hop-by-hop / Host) onto the outbound
		// request. Set the resolved envelope header separately below.
		for k, vv := range req.Header {
			canon := http.CanonicalHeaderKey(k)
			if _, ok := hopByHopHeaders[canon]; ok {
				continue
			}
			if canon == "Host" || canon == http.CanonicalHeaderKey(rawProxyEnvelopeHeader) {
				continue
			}
			outbound.Header[canon] = append([]string(nil), vv...)
		}

		outbound.Header.Set(rawProxyEnvelopeHeader, upstream)

		// Forward the inbound Content-Length so the chunked-vs-known
		// framing decision propagates end-to-end. -1 means chunked.
		outbound.ContentLength = req.ContentLength
		
		// Keep credential failures local and avoid exposing credential details
		// in a response to the proxy caller.
		if o.Authorize == nil || o.Authorize(outbound) != nil {
			http.Error(w, "ap proxy: could not obtain AuthProxy credentials", http.StatusServiceUnavailable)
			return
		}

		// AuthProxy can return response headers while this hop is still
		// uploading. Disable HTTP/1's automatic request-body drain before
		// forwarding so an early response flush cannot consume upload bytes
		// owned by the outbound transport. HTTP/2 is already full duplex;
		// test writers may not implement the optional capability.
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			http.Error(w, fmt.Sprintf("ap proxy: enable full duplex: %s", err), http.StatusInternalServerError)
			return
		}

		resp, err := http.DefaultTransport.RoundTrip(outbound)
		if err != nil {
			http.Error(w, fmt.Sprintf("ap proxy: %s", err), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		if o.Logger != nil {
			o.Logger.Printf("[%d] %s %s", resp.StatusCode, req.Method, upstream)
		}

		for k, vv := range resp.Header {
			canon := http.CanonicalHeaderKey(k)
			if _, ok := hopByHopHeaders[canon]; ok {
				continue
			}
			for _, v := range vv {
				w.Header().Add(canon, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		// Flush after headers so SSE clients see the response open
		// before any body bytes arrive.
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = io.Copy(&flushWriter{w: w}, resp.Body)
	}
}

// flushWriter calls Flush after every Write so chunked / SSE bodies
// tick out as the upstream emits them rather than being held in the
// server's default bufio.Writer.
type flushWriter struct {
	w http.ResponseWriter
}

// Write forwards bytes and flushes any buffered response data.
func (fw *flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if f, ok := fw.w.(http.Flusher); ok {
		f.Flush()
	}
	return n, err
}

// StartListener boots a one-shot streaming proxy on addr (use ":0" for an
// ephemeral port). It returns the bound URL and a shutdown function for the
// caller to release the listener when the child process exits. The shutdown
// function forcibly closes active connections if graceful shutdown fails.
func (o Options) StartListener(addr string) (string, func(context.Context) error, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	srv := o.listenerServer(ln, true)
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed && o.Logger != nil {
			o.Logger.Printf("ap proxy listener: %v", err)
		}
	}()
	shutdown := func(ctx context.Context) error {
		err := srv.Shutdown(ctx)
		if err != nil {
			_ = srv.Close()
		}
		return err
	}
	return "http://" + ln.Addr().String(), shutdown, nil
}

// ParseUpstreamBase parses the absolute HTTP(S) upstream base URL.
func ParseUpstreamBase(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("invalid --upstream-base: %w", err)
	}
	if !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("--upstream-base must be an absolute http(s) URL")
	}
	return u, nil
}

// RunListener serves the streaming proxy until the listener fails or ctx is
// canceled. Cancellation closes active connections to interrupt long-lived
// streams and releases the listening socket.
func (o Options) RunListener(ctx context.Context, ip string, port int) error {
	// Signed CLI callers may already supply a bracketed IPv6 literal.
	if strings.HasPrefix(ip, "[") && strings.HasSuffix(ip, "]") {
		ip = ip[1 : len(ip)-1]
	}
	addr := net.JoinHostPort(ip, strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if o.Logger != nil {
		o.Logger.Printf("ap proxy listening on %s", ln.Addr())
		o.Logger.Printf("forwarding through %s/api/v1/connections/%s/_proxyRaw", strings.TrimRight(o.APIURL, "/"), o.ConnectionID)
		if o.UpstreamBase != nil {
			o.Logger.Printf("upstream-base: %s", o.UpstreamBase.String())
		} else {
			o.Logger.Printf("no --upstream-base; callers must set %s on each inbound request", rawProxyEnvelopeHeader)
		}
	}
	server := o.listenerServer(ln, false)
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(closed)
		_ = server.Close()
	})

	err = server.Serve(ln)
	// Serve may return as soon as Close releases the listening
	// socket. Wait for the callback to finish closing active streams too.
	if !stop() {
		<-closed
	}
	if errors.Is(err, http.ErrServerClosed) && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// listenerServer configures the relay for its actual bind address and mode.
// Loopback listeners guard against browser requests from other origins, with
// the one-shot mode accommodating headers supplied by curl or wget.
func (o Options) listenerServer(ln net.Listener, oneShot bool) *http.Server {
	handler := o.Handler()
	if addr, ok := ln.Addr().(*net.TCPAddr); ok && addr.IP.IsLoopback() {
		handler = loopbackHandler(handler, oneShot)
	}
	return &http.Server{
		Addr:    ln.Addr().String(),
		Handler: handler,
		// Disable HTTP/2 — h2's framing rules collide with the
		// streaming semantics we're trying to preserve.
		TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
	}
}
