package openapicompiler

import "github.com/rmorlok/authproxy/internal/schema/common"

// SchemaBundleLimits bounds the work required to bundle one schema. JSON
// limits depth and values per target. Its MaxBytes charges resolved target
// JSON and copied location text, and separately caps the final bundle.
type SchemaBundleLimits struct {
	JSON          common.JSONDecodeLimits
	MaxReferences int // Total schema reference edges, including repeated links.
}

// valid reports whether all required bundling limits have a positive bound.
func (l SchemaBundleLimits) valid() bool {
	return l.JSON.MaxBytes > 0 &&
		l.JSON.MaxDepth > 0 &&
		l.JSON.MaxValues > 0 &&
		l.MaxReferences > 0
}
