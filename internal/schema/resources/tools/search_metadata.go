package tools

import "unicode/utf8"

const (
	// SearchKeywordsAnnotation names the optional plain-text search metadata on
	// a standalone Tool or an authored ToolSet template.
	SearchKeywordsAnnotation = "agent.authproxy.net/keywords"

	// MaxSearchKeywordsBytes bounds the annotation text used for search.
	MaxSearchKeywordsBytes = 1024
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
