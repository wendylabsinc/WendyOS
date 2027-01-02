// Package keyid identifies a public key consistently on agents and clients.
package keyid

import (
	"crypto/sha256"
	"encoding/hex"
)

// Fingerprint returns "sha256:<hex>" of a SubjectPublicKeyInfo DER.
func Fingerprint(spki []byte) string {
	sum := sha256.Sum256(spki)
	return "sha256:" + hex.EncodeToString(sum[:])
}
