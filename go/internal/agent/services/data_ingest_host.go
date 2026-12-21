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
	device, err := hostedDevice(certPEM)
	if err != nil {
		return "", err
	}
	return hostedIngestLabel(device) + ".ingest.data.wendy.dev", nil
}

func hostedIngestLabel(device certs.WendyIdentity) string {
	return "uuid-" + device.TenantUUID
}

func hostedDevice(certPEM string) (certs.WendyIdentity, error) {
	leaf, err := certs.ParseStoredLeaf(certPEM)
	if err != nil {
		return certs.WendyIdentity{}, fmt.Errorf("reading the enrolled device certificate for hosted Wendy Data: %w", err)
	}
	principal, ok := certs.TenantPrincipalFromCert(leaf)
	if !ok {
		return certs.WendyIdentity{}, errors.New("hosted Wendy Data requires enrollment with a device certificate containing exactly one tenant SPIFFE principal")
	}
	device, err := certs.ParseDevicePrincipal(principal)
	if err != nil {
		return certs.WendyIdentity{}, fmt.Errorf("hosted Wendy Data requires enrollment with a PKI device certificate: %w", err)
	}
	if device.TenantUUID == uuid.Nil.String() {
		return certs.WendyIdentity{}, errors.New("hosted Wendy Data requires a device certificate with a nonzero tenant UUID")
	}
	return device, nil
}
