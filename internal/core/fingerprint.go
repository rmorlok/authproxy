package core

import (
	"crypto/sha256"
	"encoding/hex"
)

// sha256Hex returns the digest used to bind queries and catalogs to cached results.
func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
