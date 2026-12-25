package common

import (
	"bytes"
	"regexp"
)

var yaml12Directive = regexp.MustCompile(`^%YAML[ \t]+0?1\.0?(2)(?:[ \t]+(?:#.*)?)?$`)

// yamlWithSupportedVersion adapts a leading YAML 1.2 directive for yaml.v3,
// which accepts only 1.1 in the directive but resolves scalars independently
// of it. Keeping the directive lets the parser enforce document start and
// directive syntax. This replaces one byte in a copy only when needed.
func yamlWithSupportedVersion(raw []byte) []byte {
	remaining := bytes.TrimPrefix(raw, []byte("\uFEFF"))
	for len(remaining) > 0 {
		lineEnd := bytes.IndexAny(remaining, "\r\n")
		line := remaining
		if lineEnd >= 0 {
			line = remaining[:lineEnd]
		}

		if match := yaml12Directive.FindSubmatchIndex(line); match != nil {
			normalized := bytes.Clone(raw)
			normalized[len(raw)-len(remaining)+match[2]] = '1'
			return normalized
		}

		// Look past blank lines, comments, and other directives, then stop
		// before document content where the same text can be literal data.
		trimmed := bytes.TrimLeft(line, " \t")
		if lineEnd < 0 || (len(trimmed) > 0 && trimmed[0] != '#' && !bytes.HasPrefix(line, []byte("%"))) {
			break
		}
		remaining = remaining[lineEnd+1:]
	}
	return raw
}
