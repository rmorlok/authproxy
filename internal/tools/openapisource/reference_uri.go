package openapisource

import (
	"errors"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrInvalidReferenceURI identifies a malformed URI or a relative reference
// that cannot be applied to its document's base URI.
var ErrInvalidReferenceURI = errors.New("invalid OpenAPI reference URI")

// parseReferenceURI parses a literal URI reference without performing I/O.
// Errors omit the input because it can contain private query parameters.
func parseReferenceURI(raw string) (*url.URL, error) {
	if !utf8.ValidString(raw) || strings.Contains(raw, "{{") || strings.Contains(raw, "}}") ||
		strings.Count(raw, "#") > 1 || strings.ContainsFunc(raw, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return nil, ErrInvalidReferenceURI
	}

	// net/url does not validate escapes in RawQuery or Opaque.
	if _, err := url.PathUnescape(raw); err != nil {
		return nil, ErrInvalidReferenceURI
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil {
		return nil, ErrInvalidReferenceURI
	}
	// net/url cannot preserve an explicit empty authority on a relative URI.
	// Reject it before it could select a path on the referring document's host.
	if strings.HasPrefix(raw, "//") && parsed.Host == "" {
		return nil, ErrInvalidReferenceURI
	}
	return parsed, nil
}

// resolveDocumentURI resolves a parsed reference against a fragment-free base.
// A missing base still permits absolute references and references to the inline
// document itself. Opaque bases such as URNs have no directory for path lookup.
func resolveDocumentURI(base, reference *url.URL) (*url.URL, error) {
	if reference.IsAbs() {
		resolved := *reference
		return &resolved, nil
	}

	samePath := reference.Host == "" && reference.Path == ""
	hasQuery := reference.ForceQuery || reference.RawQuery != ""
	if base == nil {
		if !samePath || hasQuery {
			return nil, ErrInvalidReferenceURI
		}
		resolved := *reference
		return &resolved, nil
	}
	if samePath {
		// Inherit the path byte for byte, preserving an empty path or query
		// delimiter. A query-only reference replaces the inherited query.
		resolved := *base
		if hasQuery {
			resolved.RawQuery, resolved.ForceQuery = reference.RawQuery, reference.ForceQuery
		}
		resolved.Fragment, resolved.RawFragment = reference.Fragment, reference.RawFragment
		return &resolved, nil
	}
	if base.Opaque != "" {
		return nil, ErrInvalidReferenceURI
	}
	resolved := base.ResolveReference(reference)
	if reference.Host == "" {
		resolved.OmitHost = base.OmitHost
	}
	return resolved, nil
}

// documentURIKey computes an offline lookup identity. It normalizes scheme and
// host case, escape hex case, and literal dot segments. Escaped separators,
// query ordering and delimiters, ports, and path and query case are preserved.
// The original URI remains available to the caller as provenance.
func documentURIKey(uri *url.URL) string {
	if uri == nil {
		return ""
	}
	key := *uri
	key.Fragment, key.RawFragment = "", ""
	key.Scheme = strings.ToLower(key.Scheme)
	if strings.HasPrefix(key.Host, "[") {
		// IPv6 address digits are case-insensitive. An interface zone is an
		// OS identifier and keeps its case through lookup normalization.
		host, zone, hasZone := strings.Cut(key.Host, "%")
		key.Host = strings.ToLower(host)
		if hasZone {
			key.Host += "%" + zone
		}
	} else {
		key.Host = strings.ToLower(key.Host)
	}
	if key.IsAbs() && key.Opaque == "" {
		key = *(&url.URL{}).ResolveReference(&key)
	}
	return normalizeURIEscapes(key.String())
}

// normalizeURIEscapes folds hexadecimal digits only. Decoding percent escapes
// could change a slash or other reserved character into a delimiter.
func normalizeURIEscapes(uri string) string {
	firstEscape := strings.IndexByte(uri, '%')
	if firstEscape < 0 {
		return uri
	}
	key := []byte(uri)
	for i := firstEscape; i+2 < len(key); i++ {
		if key[i] != '%' {
			continue
		}
		for j := i + 1; j <= i+2; j++ {
			if key[j] >= 'a' && key[j] <= 'f' {
				key[j] -= 'a' - 'A'
			}
		}
		i += 2
	}
	return string(key)
}
