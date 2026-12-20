package tools

import "unicode/utf8"

const (
	// SearchKeywordsAnnotation names the optional plain-text search metadata on
	// a standalone Tool or an authored ToolSet template.
	SearchKeywordsAnnotation = "agent.authproxy.net/keywords"

	// MaxSearchKeywordsBytes bounds the annotation text used for search.
	MaxSearchKeywordsBytes = 1024

	// UsageAnnotation contains plain-text guidance for a full Tool description.
	UsageAnnotation = "agent.authproxy.net/usage"
	// ExamplesAnnotation contains a JSON array of invocation argument objects.
	ExamplesAnnotation = "agent.authproxy.net/examples"
	// MaxUsageAnnotationBytes bounds the UTF-8 guidance text exposed to agents.
	MaxUsageAnnotationBytes = 2048
	// MaxExamplesAnnotationBytes bounds the encoded examples array exposed to agents.
	MaxExamplesAnnotationBytes = 8192
)

// BoundedSearchKeywords returns keyword text that search can safely consume.
// Invalid UTF-8 or oversized metadata contributes no keywords. Other Tool
// metadata and execution remain usable, including for previously stored Tools.
func BoundedSearchKeywords(text string) string {
	if len(text) > MaxSearchKeywordsBytes || !utf8.ValidString(text) {
		return ""
	}
	return text
}
