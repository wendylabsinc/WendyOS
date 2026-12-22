package cloudaccess

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// CertCommonName extracts the Subject CN from a PEM-encoded certificate.
// It normalizes the input with certs.LeafCertificatePEM first because
// pki-core certificates can contain trailing ASN.1 bytes that cause
// x509.ParseCertificate to fail on the raw stored PEM.
func CertCommonName(pemCertificate string) (string, error) {
	leafPEM, err := certs.LeafCertificatePEM(pemCertificate)
	if err != nil {
		return "", fmt.Errorf("normalizing certificate PEM: %w", err)
	}
	block, _ := pem.Decode([]byte(leafPEM))
	if block == nil {
		return "", fmt.Errorf("decoding certificate PEM")
	}
	parsed, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("parsing certificate: %w", err)
	}
	return parsed.Subject.CommonName, nil
}

// StoredCertIdentityURN builds the authoritative Wendy identity URN from a
// stored certificate's org/user/asset fields, or "" when there is no positive
// org id to anchor it (a legacy entry that predates org-scoped identity).
func StoredCertIdentityURN(cert config.CertificateInfo) string {
	if cert.OrganizationID <= 0 {
		return ""
	}
	if cert.UserID != "" {
		if strings.Contains(cert.UserID, ":") {
			// A ':' would make the URN unreadable for every identity parser;
			// refresh CN-only rather than minting a cert nothing can parse.
			return ""
		}
		return certs.UserURN(int32(cert.OrganizationID), cert.UserID)
	}
	if cert.AssetID > 0 {
		return certs.AssetURN(int32(cert.OrganizationID), int32(cert.AssetID))
	}
	return ""
}
