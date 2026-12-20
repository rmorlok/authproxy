package common

import (
	"encoding/json"
	"strings"
)

// MaxJSONSchemaNumberDigits bounds the rational expansion of numbers passed
// to the native JSON Schema compiler and validator. It stays within the range
// supported by the exact arithmetic used for numeric keywords.
const MaxJSONSchemaNumberDigits = 4096

// JSONNumberWithinLimit reports whether a decoded JSON number's mantissa
// digit count plus absolute decimal exponent fits MaxJSONSchemaNumberDigits.
// The check preserves the original spelling and precision.
// The number must already have valid JSON syntax.
func JSONNumberWithinLimit(number json.Number) bool {
	remaining := MaxJSONSchemaNumberDigits
	mantissa, exponent := string(number), ""
	if index := strings.IndexAny(mantissa, "eE"); index >= 0 {
		mantissa, exponent = mantissa[:index], mantissa[index+1:]
	}
	for _, c := range mantissa {
		if c >= '0' && c <= '9' {
			if remaining == 0 {
				return false
			}
			remaining--
		}
	}
	exponent = strings.TrimLeft(exponent, "+-")
	// Check before multiplying so long exponents cannot overflow an int.
	magnitude := 0
	for _, c := range exponent {
		digit := int(c - '0')
		if magnitude > remaining/10 || (magnitude == remaining/10 && digit > remaining%10) {
			return false
		}
		magnitude = magnitude*10 + digit
	}
	return true
}
