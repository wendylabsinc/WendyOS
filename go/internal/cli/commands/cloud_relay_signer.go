package commands

import (
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Tunnel request signatures use the primary operator identity. An explicitly
// supplied signing pair must belong to the active session's operator principal.
func tunnelPrincipalSigner(auth *config.AuthConfig) (func([]byte) ([]byte, error), error) {
	return configuredTunnelSigner(auth, cloudrelay.PrincipalSigner)
}

func configuredTunnelSigner(auth *config.AuthConfig, signer func(string, []byte) (func([]byte) ([]byte, error), error)) (func([]byte) ([]byte, error), error) {
	if len(auth.Certificates) == 0 {
		return nil, fmt.Errorf("no operator certificate")
	}
	cert := auth.Certificates[0]
	certPath, keyPath := os.Getenv("WENDY_TUNNEL_SIGNING_CERT"), os.Getenv("WENDY_TUNNEL_SIGNING_KEY")
	if certPath == "" && keyPath == "" {
		key, err := cert.PrivateKeyPEM()
		if err != nil {
			return nil, err
		}
		return signer(cert.PemCertificate, []byte(key))
	}
	if certPath == "" || keyPath == "" {
		return nil, fmt.Errorf("set both WENDY_TUNNEL_SIGNING_CERT and WENDY_TUNNEL_SIGNING_KEY")
	}
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("reading tunnel signing certificate: %w", err)
	}
	leafPEM, err := certs.LeafCertificatePEM(string(certPEM))
	if err != nil {
		return nil, err
	}
	leaves, err := certs.ParseCertsFromPEM([]byte(leafPEM))
	if err != nil || len(leaves) != 1 {
		return nil, fmt.Errorf("invalid tunnel signing certificate")
	}
	principal, ok := certs.TenantPrincipalFromCert(leaves[0])
	if !ok || principal != cert.PrincipalURI {
		return nil, fmt.Errorf("tunnel signing certificate does not belong to the logged-in operator")
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("reading tunnel signing key: %w", err)
	}
	defer clear(key)
	return signer(leafPEM, key)
}
