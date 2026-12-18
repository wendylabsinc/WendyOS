package operatormesh

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/cli/netmesh/carriers"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperatorlink"
	"github.com/wendylabsinc/wendy/go/internal/shared/revocation"
	"github.com/wendylabsinc/wendy/go/internal/testutil/crltest"
)

// A wendy net session outlives the CRL it held at Open. Each router attachment
// must staple the newest CRL this process holds, not the one from load time.
func TestRouterAttachmentStaplesCurrentCRL(t *testing.T) {
	p := crltest.New(t, true)
	previous := revocation.Default
	revocation.Default = revocation.New(p.Client)
	defer func() { revocation.Default = previous }()
	p.Respond(nil, 503) // The CLI cache is empty when the session opens.
	leaf := p.Issue(t, 42, "spiffe://wendy.sh/tenant/11111111-1111-4111-8111-111111111111/operator/alice")
	credentials, err := localmesh.NewOperatorCredentials(leaf.PEM, p.PEM, leaf.KeyPEM, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if len(credentials.Certificate.OCSPStaple) != 0 {
		t.Fatal("fixture loaded a staple")
	}
	session := &Session{Node: &localmesh.Node{Credentials: credentials}, routerConfig: meshoperatorlink.ClientConfig{Roots: []*x509.Certificate{p.CA}}}

	// Later the CLI fetches a CRL.
	p.Publish(t, 2)
	revocation.Default.Refresh(context.Background())

	stop := errors.New("captured")
	var presented *tls.Certificate
	err = session.connectRouter(context.Background(), carriers.Candidate{}, func(config *tls.Config) (*tls.Conn, error) {
		presented = &config.Certificates[0]
		if config.GetClientCertificate != nil {
			presented, _ = config.GetClientCertificate(&tls.CertificateRequestInfo{})
		}
		return nil, stop
	})
	if !errors.Is(err, stop) || presented == nil {
		t.Fatalf("router dial did not present a certificate: %v", err)
	}
	crl, err := x509.ParseRevocationList(presented.OCSPStaple)
	if err != nil {
		t.Fatalf("attachment stapled no current CRL: %v", err)
	}
	if crl.Number.Int64() != 2 {
		t.Fatalf("stapled CRL %d, want the newest (2)", crl.Number.Int64())
	}
}
