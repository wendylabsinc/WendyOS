package cloudaccess

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/asn1"
	"fmt"
	"slices"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
)

// OidLiteOperator is id-kp-wendyLiteOperator, the EKU pki-core sets on every
// P-256 operator leaf and on no other certificate.
var OidLiteOperator = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 65441, 1, 9}

// CheckLiteOperatorLeaf refuses anything but pki-core's Lite profile: a P-256
// key and EKU exactly {clientAuth, id-kp-wendyLiteOperator}.
func CheckLiteOperatorLeaf(leafPEM string) error {
	leaves, err := certs.ParseCertsFromPEM([]byte(leafPEM))
	if err != nil || len(leaves) != 1 {
		return fmt.Errorf("invalid Lite operator certificate")
	}
	leaf := leaves[0]
	key, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() ||
		!slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}) ||
		len(leaf.UnknownExtKeyUsage) != 1 || !leaf.UnknownExtKeyUsage[0].Equal(OidLiteOperator) {
		return fmt.Errorf("pki-core did not return a Lite operator certificate (P-256, clientAuth + 1.3.6.1.4.1.65441.1.9)")
	}
	return nil
}
