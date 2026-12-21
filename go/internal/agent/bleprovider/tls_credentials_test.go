//go:build darwin || linux

package bleprovider

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// Use enrolled device identities under a shared trust anchor.
func resumptionCredentials(t *testing.T) (issue func(meshid.Device) *localmesh.Credentials, high, low *localmesh.Credentials) {
	t.Helper()
	return resumptionCredentialsWithLite(t, meshid.Device{})
}

func resumptionCredentialsWithLite(t *testing.T, classicalPeer meshid.Device) (issue func(meshid.Device) *localmesh.Credentials, high, low *localmesh.Credentials) {
	t.Helper()
	return resumptionCredentialsWithIssuer(t, classicalPeer, classicalPeer.Tenant().String()+" Lite Device CA")
}

func resumptionCredentialsWithIssuer(t *testing.T, alternatePeer meshid.Device, issuerName string) (issue func(meshid.Device) *localmesh.Credentials, high, low *localmesh.Credentials) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	root, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	chain := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	serial := int64(1)
	alternateIssuer, alternateKey, alternateChain := root, key, chain
	if alternatePeer.IsValid() {
		alternateKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		serial++
		intermediate := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: issuerName},
			NotBefore:    root.NotBefore, NotAfter: root.NotAfter,
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, MaxPathLenZero: true,
		}
		issuerDER, err := x509.CreateCertificate(rand.Reader, intermediate, root, alternateKey.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		alternateIssuer, err = x509.ParseCertificate(issuerDER)
		if err != nil {
			t.Fatal(err)
		}
		alternateChain = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuerDER})) + chain
	}
	issue = func(device meshid.Device) *localmesh.Credentials {
		t.Helper()
		leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		uri, err := url.Parse(device.Principal())
		if err != nil {
			t.Fatal(err)
		}
		serial++
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}
		issuer, issuerKey, issuerChain := root, key, chain
		if device == alternatePeer {
			issuer, issuerKey, issuerChain = alternateIssuer, alternateKey, alternateChain
		}
		der, err := x509.CreateCertificate(rand.Reader, leaf, issuer, &leafKey.PublicKey, issuerKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalECPrivateKey(leafKey)
		if err != nil {
			t.Fatal(err)
		}
		credentials, err := localmesh.NewCredentials(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), issuerChain, string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})))
		if err != nil {
			t.Fatal(err)
		}
		return credentials
	}
	lowID := selfFixture.UUID()
	lowID[15]-- // Deliberately collide with the client's advertised UUID prefix.
	return issue, issue(selfFixture), issue(meshid.NewDevice(testTenant, lowID))
}
