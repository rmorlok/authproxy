package tools

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBoundedSearchKeywords checks the byte limit and Unicode handling of the
// optional metadata read by candidate search.
func TestBoundedSearchKeywords(t *testing.T) {
	accepted := strings.Repeat("é", MaxSearchKeywordsBytes/2)
	for _, test := range []struct {
		name, input, want string
	}{
		{"missing", "", ""},
		{"ordinary text", "meetings, appointments", "meetings, appointments"},
		{"exact byte limit", accepted, accepted},
		{"exceeds byte limit", accepted + "a", ""},
		{"invalid UTF-8", "abc\xff", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, BoundedSearchKeywords(test.input))
		})
	}
}
