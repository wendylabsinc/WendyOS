package certs

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"
)

func TestPermitsUsageRejectsUnknownEKUs(t *testing.T) {
	for _, usage := range []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageAny} {
		cert := &x509.Certificate{ExtKeyUsage: []x509.ExtKeyUsage{usage}, UnknownExtKeyUsage: []asn1.ObjectIdentifier{{1, 2, 3, 4}}}
		if permitsUsage(cert, usage) {
			t.Fatal("mixed known and unknown EKUs accepted")
		}
		cert.UnknownExtKeyUsage = nil
		if !permitsUsage(cert, usage) {
			t.Fatal("known EKU rejected")
		}
	}
}

// Path building makes a bounded number of signature checks. Exceeding the
// bound is a final rejection; an ordinary missing issuer stays an issuer-path
// failure.
func TestPeerChainBoundedSignatureChecks(t *testing.T) {
	now := time.Now()
	serial := int64(0)
	issue := func(subject, issuer string, ca bool, pub ed25519.PublicKey, signer ed25519.PrivateKey) *x509.Certificate {
		t.Helper()
		serial++
		template := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: subject}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true, IsCA: ca, KeyUsage: x509.KeyUsageDigitalSignature}
		if ca {
			template.KeyUsage |= x509.KeyUsageCertSign
		}
		der, err := x509.CreateCertificate(rand.Reader, template, &x509.Certificate{Subject: pkix.Name{CommonName: issuer}}, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	key := func() (ed25519.PublicKey, ed25519.PrivateKey) {
		t.Helper()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return pub, priv
	}
	rootPub, rootKey := key()
	root := issue("root", "root", true, rootPub, rootKey)
	for _, tc := range []struct {
		name    string
		width   int
		limited bool
	}{{"one issuer per level", 1, false}, {"several issuers per level", 3, true}} {
		t.Run(tc.name, func(t *testing.T) {
			// Every level holds width issuers sharing one subject and key. The
			// top level names an issuer that is not presented.
			const levels = 5
			var peers []*x509.Certificate
			_, signer := key()
			for level := levels; level > 0; level-- {
				pub, priv := key()
				for range tc.width {
					peers = append(peers, issue(fmt.Sprint("level ", level), fmt.Sprint("level ", level+1), true, pub, signer))
				}
				signer = priv
			}
			leafPub, _ := key()
			leaf := issue("leaf", "level 1", false, leafPub, signer)
			_, err := VerifyPeerCertificateChainWindow(leaf, peers, []*x509.Certificate{root}, x509.ExtKeyUsageClientAuth, now, now)
			if err == nil || errors.Is(err, ErrSignatureCheckLimit) != tc.limited || IsIssuerPathError(err) == tc.limited {
				t.Fatalf("err=%v limited=%v path=%v", err, errors.Is(err, ErrSignatureCheckLimit), IsIssuerPathError(err))
			}
		})
	}
}
