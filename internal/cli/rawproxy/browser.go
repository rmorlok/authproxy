package rawproxy

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// loopbackHandler rejects browser requests from other origins and requests
// using non-loopback host names (which could be used for DNS rebinding).
// Non-browser clients such as curl and wget need no Origin or fetch metadata.
func loopbackHandler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if !allowedLoopbackRequest(req) {
			http.Error(w, "ap proxy: disallowed loopback request", http.StatusForbidden)
			return
		}
		next(w, req)
	}
}

// allowedLoopbackRequest checks both browser origin signals before forwarding
// any request. Some browser requests omit Origin, so we also check fetch
// metadata when present.
func allowedLoopbackRequest(req *http.Request) bool {
	authority, ok := loopbackAuthority(req.Host)
	if !ok {
		return false
	}

	fetchSites := req.Header.Values("Sec-Fetch-Site")
	if len(fetchSites) > 0 && (len(fetchSites) != 1 || (fetchSites[0] != "same-origin" && fetchSites[0] != "none")) {
		return false
	}

	origins := req.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	origin, err := url.Parse(origins[0])
	if err != nil || origin.Scheme != "http" || origin.User != nil || origin.Path != "" || origin.ForceQuery || origin.RawQuery != "" || strings.Contains(origins[0], "#") {
		return false
	}
	originAuthority, ok := loopbackAuthority(origin.Host)
	return ok && originAuthority == authority
}

// loopbackAuthority normalizes a local HTTP authority for origin comparison.
// The only accepted DNS name is localhost (with an optional trailing dot),
// and IP literals must be loopback addresses. Omitted ports mean port 80.
func loopbackAuthority(authority string) (string, bool) {
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		host, port = authority, "80"
	}
	bracketed := strings.HasPrefix(authority, "[")
	// SplitHostPort removes brackets when a port is present.
	if err != nil && bracketed && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNumber == 0 {
		return "", false
	}

	host = strings.ToLower(host)
	if !bracketed && (host == "localhost" || host == "localhost.") {
		return net.JoinHostPort(host, strconv.FormatUint(portNumber, 10)), true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" || !ip.Unmap().IsLoopback() || ip.Is6() != bracketed {
		return "", false
	}
	return net.JoinHostPort(ip.String(), strconv.FormatUint(portNumber, 10)), true
}
