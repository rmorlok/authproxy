package rawproxy

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// loopbackHandler rejects browser requests from other origins. The ephemeral
// one-shot listener permits CLI-supplied Origin and Host headers when there is
// no browser fetch metadata, so callers can test upstream HTTP behavior.
func loopbackHandler(next http.HandlerFunc, oneShot bool) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if !allowedLoopbackRequest(req, oneShot) {
			http.Error(w, "ap proxy: disallowed loopback request", http.StatusForbidden)
			return
		}
		next(w, req)
	}
}

// allowedLoopbackRequest checks fetch metadata for both listener modes. The
// long-running listener always validates Host and Origin. For one-shot mode,
// validate them when fetch metadata identifies a browser request.
func allowedLoopbackRequest(req *http.Request, oneShot bool) bool {
	fetchSites := req.Header.Values("Sec-Fetch-Site")
	if len(fetchSites) > 0 &&
		(len(fetchSites) != 1 ||
			(fetchSites[0] != "same-origin" && fetchSites[0] != "none")) {
		return false
	}
	if oneShot && len(fetchSites) == 0 {
		return true
	}

	authority, ok := loopbackAuthority(req.Host)
	if !ok {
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
	if err != nil ||
		origin.Scheme != "http" ||
		origin.User != nil ||
		origin.Path != "" ||
		origin.ForceQuery ||
		origin.RawQuery != "" ||
		strings.Contains(origins[0], "#") {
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
