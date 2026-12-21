package certs

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"strings"
	"testing"
	"time"
)

// A peer certificate's dates are pki-core's clock: 30 s off either way is
// accepted, 90 s off is refused, naming the clock (WDY-4643). Mesh admission
// and the agent's ML-DSA path share this check.
func TestPeerChainClockSkew(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	mint := func(notBefore, notAfter time.Time, ca bool, parent *x509.Certificate, parentKey ed25519.PrivateKey) (*x509.Certificate, ed25519.PrivateKey) {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		c := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "skew"}, NotBefore: notBefore, NotAfter: notAfter,
			BasicConstraintsValid: true, IsCA: ca, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		if ca {
			c.KeyUsage |= x509.KeyUsageCertSign
		}
		if parent == nil {
			parent, parentKey = c, key
		}
		der, err := x509.CreateCertificate(rand.Reader, c, parent, pub, parentKey)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return parsed, key
	}
	root, rootKey := mint(now.Add(-time.Hour), now.Add(time.Hour), true, nil, nil)
	for _, c := range []struct {
		name                string
		notBefore, notAfter time.Time
		ok                  bool
	}{
		{"pki 30s ahead", now.Add(30 * time.Second), now.Add(time.Hour), true},
		{"pki 90s ahead", now.Add(90 * time.Second), now.Add(time.Hour), false},
		{"expiry 30s ago", now.Add(-time.Hour), now.Add(-30 * time.Second), true},
		{"expiry 90s ago", now.Add(-time.Hour), now.Add(-90 * time.Second), false},
	} {
		leaf, _ := mint(c.notBefore, c.notAfter, false, root, rootKey)
		_, err := VerifyPeerCertificateChainWindow(leaf, nil, []*x509.Certificate{root}, x509.ExtKeyUsageClientAuth, now, now)
		if c.ok != (err == nil) || err != nil && !strings.Contains(err.Error(), "clock") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
