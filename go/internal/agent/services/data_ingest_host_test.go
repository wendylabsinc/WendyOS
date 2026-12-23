package services

import (
	"crypto/rand"
	"crypto/x509"
	"math/big"
	"net/url"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
)

func TestHostedIngestHost(t *testing.T) {
	const tenant = "ba728af0-2719-412c-a239-a56d27a70fc5"
	principal := certs.DeviceSPIFFEURI(tenant, "fleet/robot")
	const want = "uuid-ba728af0-2719-412c-a239-a56d27a70fc5.ingest.data.wendy.dev"

	ca := newRenewCA(t)
	makeLeaf := func(t *testing.T, uris ...string) string {
		t.Helper()
		leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: ca.cert.NotBefore, NotAfter: ca.cert.NotAfter}
		for _, raw := range uris {
			uri, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			leaf.URIs = append(leaf.URIs, uri)
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, ca.cert, ca.key.Public(), ca.key)
		if err != nil {
			t.Fatal(err)
		}
		return pemBlock("CERTIFICATE", der)
	}

	t.Run("certificate bundle", func(t *testing.T) {
		certPEM := makeLeaf(t, certs.AssetURN(7, 42), principal) + ca.pem
		got, err := hostedIngestHost(certPEM)
		if err != nil || got != want {
			t.Errorf("hostedIngestHost() = %q, %v; want %q", got, err, want)
		}
	})
	t.Run("ML-DSA leaf", func(t *testing.T) {
		leaf, _ := mldsaDevice(t, principal)
		got, err := hostedIngestHost(leaf)
		if err != nil || got != want {
			t.Errorf("hostedIngestHost() = %q, %v; want %q", got, err, want)
		}
	})

	for _, tc := range []struct {
		name string
		uris []string
	}{
		{"missing principal", nil},
		{"legacy identity", []string{certs.AssetURN(7, 42)}},
		{"ambiguous principals", []string{principal, certs.DeviceSPIFFEURI(tenant, "other")}},
		{"service asset", []string{certs.AssetSPIFFEURI(tenant, 42)}},
		{"malformed tenant UUID", []string{certs.DeviceSPIFFEURI("example", "robot")}},
		{"noncanonical tenant UUID", []string{certs.DeviceSPIFFEURI(strings.ToUpper(tenant), "robot")}},
		{"zero tenant UUID", []string{certs.DeviceSPIFFEURI("00000000-0000-0000-0000-000000000000", "robot")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := hostedIngestHost(makeLeaf(t, tc.uris...))
			if err == nil || got != "" {
				t.Errorf("hostedIngestHost() = %q, %v; want no host and an identity error", got, err)
			}
		})
	}
	for _, certPEM := range []string{"", "invalid PEM"} {
		if got, err := hostedIngestHost(certPEM); err == nil || got != "" {
			t.Errorf("hostedIngestHost(%q) = %q, %v; want no host and a certificate error", certPEM, got, err)
		}
	}
}
