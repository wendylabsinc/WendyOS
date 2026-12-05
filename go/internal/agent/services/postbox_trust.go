package services

import (
	"bytes"
	"crypto/x509"
	"embed"
	"fmt"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
)

// Wendy's platform roots were exported from the PKI tenant EST cacerts
// endpoints on 2026-12-01 at est.dev.pki.wendy.sh and est.pki.wendy.dev,
// and independently re-verified against those endpoints on 2026-12-02.
// SHA-256 of the Dev certificate: 8400e9a5a5a20122b45840cb7bba358d8871e1af7bb93327dbd8e78f9e90562d.
// SHA-256 of the Prod certificate: df56c68a1ab885dc124454504eeb564697e448fc88665a1b529d3baf56fdb778.
// Private distributions can package their independently provisioned platform
// root here as well. A signed software upgrade supplies the pins to devices
// that already have a rootless enrollment chain.
//
//go:embed postbox-roots/*.pem
var postboxRootFiles embed.FS

var postboxPlatformRoots = sync.OnceValues(loadPostboxPlatformRoots)

func loadPostboxPlatformRoots() (*x509.CertPool, error) {
	files, err := postboxRootFiles.ReadDir("postbox-roots")
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	for _, file := range files {
		raw, err := postboxRootFiles.ReadFile("postbox-roots/" + file.Name())
		if err != nil {
			return nil, err
		}
		parsed, err := certs.ParseCertsFromPEM(raw)
		if err != nil || len(parsed) != 1 {
			return nil, fmt.Errorf("postbox platform root %s must contain one certificate", file.Name())
		}
		root := parsed[0]
		if !bytes.Equal(root.RawSubject, root.RawIssuer) || root.CheckSignatureFrom(root) != nil {
			return nil, fmt.Errorf("postbox platform root %s is not a self-signed CA", file.Name())
		}
		roots.AddCert(root)
	}
	return roots, nil
}

// The device identity selects its platform root by proof of its certificate
// path. Cloud URL aliases and dial overrides carry no signing authority.
func postboxTrust(leaf *x509.Certificate, chain []*x509.Certificate, provisionedRoots *x509.CertPool, now time.Time) (*x509.CertPool, []*x509.Certificate, error) {
	if provisionedRoots == nil {
		return nil, nil, fmt.Errorf("postbox has no provisioned platform roots")
	}
	intermediates := x509.NewCertPool()
	for _, cert := range chain {
		intermediates.AddCert(cert)
	}
	paths, err := leaf.Verify(x509.VerifyOptions{
		Roots: provisionedRoots, Intermediates: intermediates, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("device certificate does not chain to a provisioned postbox platform root: %w", err)
	}
	// PKI's CA roles are stored in the issuer database. Certificates carry
	// the corresponding BasicConstraints, not the database role identifiers.
	// Require the CreateCustomerCA hierarchy: device leaf, Device Identity
	// CA (pathLen=0), tenant Intermediate (1), Customer Intermediate (2),
	// platform Root. This also excludes additional or omitted CA levels.
	if len(paths) != 1 || len(paths[0]) != 5 || leaf.IsCA {
		return nil, nil, fmt.Errorf("device certificate needs an unambiguous PKI device identity path")
	}
	path := paths[0]
	if !path[1].MaxPathLenZero || path[2].MaxPathLen != 1 || path[3].MaxPathLen != 2 {
		return nil, nil, fmt.Errorf("device certificate path has unexpected PKI CA constraints")
	}
	roots := x509.NewCertPool()
	roots.AddCert(path[len(path)-1])
	// Device Identity and Operator Authority are siblings under the tenant
	// Intermediate. Anchor operator verification at their common tenant CA.
	return roots, []*x509.Certificate{path[2]}, nil
}
