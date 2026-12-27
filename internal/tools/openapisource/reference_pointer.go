package openapisource

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ErrInvalidReferencePointer identifies invalid UTF-8 or JSON Pointer escapes.
var ErrInvalidReferencePointer = errors.New("invalid OpenAPI reference JSON pointer")

// ErrUnsupportedReferenceFragment identifies a fragment that is neither empty
// nor a JSON Pointer, such as a schema anchor.
var ErrUnsupportedReferenceFragment = errors.New("unsupported OpenAPI reference fragment")

// ErrReferenceTargetNotFound indicates that a pointer did not select a value.
var ErrReferenceTargetNotFound = errors.New("OpenAPI reference target not found")

var referencePointerTokenEscaper = strings.NewReplacer("~", "~0", "/", "~1")

// EscapeReferencePointerToken encodes one key for the JSON Pointer string
// form. The caller adds the separating slash and handles any URI encoding.
func EscapeReferencePointerToken(token string) string {
	return referencePointerTokenEscaper.Replace(token)
}

// referencePointer selects a value in a decoded document. The URI fragment
// has already been percent-decoded. A nil result without an error represents
// JSON null, including when the root document is null.
func referencePointer(ctx context.Context, value any, pointer string) (any, error) {
	return walkReferencePointer(ctx, value, pointer, nil)
}

// walkReferencePointer optionally visits the enclosing nodes on the direct
// pointer path. The callback does not visit the selected value or siblings.
func walkReferencePointer(
	ctx context.Context,
	value any,
	pointer string,
	visitAncestor func(any),
) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !utf8.ValidString(pointer) {
		return nil, ErrInvalidReferencePointer
	}
	if pointer == "" {
		return value, nil
	}
	if pointer[0] != '/' {
		return nil, ErrUnsupportedReferenceFragment
	}

	remaining := pointer[1:]
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		rawToken, rest, more := strings.Cut(remaining, "/")
		token, err := pointerToken(rawToken)
		if err != nil {
			return nil, err
		}
		if visitAncestor != nil {
			visitAncestor(value)
		}
		switch node := value.(type) {
		case map[string]any:
			child, ok := node[token]
			if !ok {
				return nil, ErrReferenceTargetNotFound
			}
			value = child
		case []any:
			// Array indexes use decimal digits without redundant leading zeros.
			// ParseUint rejects signs and also catches integer overflow.
			index, err := strconv.ParseUint(token, 10, 64)
			if err != nil || (len(token) > 1 && token[0] == '0') || index >= uint64(len(node)) {
				return nil, ErrReferenceTargetNotFound
			}
			value = node[index]
		default:
			return nil, ErrReferenceTargetNotFound
		}
		if !more {
			return value, nil
		}
		remaining = rest
	}
}

// pointerToken decodes exactly one JSON Pointer token. A single pass prevents
// decoded tildes from starting another escape, so ~01 denotes the key "~1".
func pointerToken(token string) (string, error) {
	firstEscape := strings.IndexByte(token, '~')
	if firstEscape < 0 {
		return token, nil
	}
	var decoded strings.Builder
	decoded.Grow(len(token))
	decoded.WriteString(token[:firstEscape])
	for i := firstEscape; i < len(token); i++ {
		if token[i] != '~' {
			decoded.WriteByte(token[i])
			continue
		}
		i++
		if i == len(token) {
			return "", ErrInvalidReferencePointer
		}
		switch token[i] {
		case '0':
			decoded.WriteByte('~')
		case '1':
			decoded.WriteByte('/')
		default:
			return "", ErrInvalidReferencePointer
		}
	}
	return decoded.String(), nil
}
