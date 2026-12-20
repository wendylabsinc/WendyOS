package services

import (
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
)

// hostedIngestHost selects the hosted silo using the same leaf the agent
// presents on its mTLS connection. The Data operator publishes one UUID alias
// per tenant alongside its human-readable hostname.
func hostedIngestHost(certPEM string) (string, error) {
	leaf, err := certs.ParseStoredLeaf(certPEM)
	if err != nil {
		return "", fmt.Errorf("reading the enrolled device certificate for hosted Wendy Data: %w", err)
	}
	principal, ok := certs.TenantPrincipalFromCert(leaf)
	if !ok {
		return "", errors.New("hosted Wendy Data requires enrollment with a device certificate containing exactly one tenant SPIFFE principal")
	}
	device, err := certs.ParseDevicePrincipal(principal)
	if err != nil {
		return "", fmt.Errorf("hosted Wendy Data requires enrollment with a PKI device certificate: %w", err)
	}
	if device.TenantUUID == uuid.Nil.String() {
		return "", errors.New("hosted Wendy Data requires a device certificate with a nonzero tenant UUID")
	}
	return "uuid-" + device.TenantUUID + ".ingest.data.wendy.dev", nil
}
