package liteenroll

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"
)

// liteCA mints a CA for the tests. A nil parent makes it self-signed.
type liteCA struct {
	cert *x509.Certificate
	key  crypto.Signer
}

func mintLiteCA(t *testing.T, tmpl *x509.Certificate, key crypto.Signer, parent *liteCA) liteCA {
	t.Helper()
	if key == nil {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key = k
	}
	signer, issuer := key, tmpl
	if parent != nil {
		signer, issuer = parent.key, parent.cert
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, key.Public(), signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return liteCA{cert, key}
}

func liteTemplate(cn string, pathLen int) *x509.Certificate {
	return &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		MaxPathLen: pathLen, MaxPathLenZero: pathLen == 0}
}

// testLiteParent is the tenant's Lite parent. In production it is signed by
// the tenant Intermediate with ML-DSA; boards never receive it.
func testLiteParent(t *testing.T) liteCA {
	return mintLiteCA(t, liteTemplate(tenant+" Lite Parent CA", 1), nil, nil)
}

// testLiteAnchorPEM is the issued Lite Device CA that pki-core serves on P-256 discovery.
func testLiteAnchorPEM(t *testing.T) []byte {
	parent := testLiteParent(t)
	lite := mintLiteCA(t, liteTemplate(tenant+" Lite Device CA", 0), nil, &parent)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: lite.cert.Raw})
}

func p256Header() http.Header {
	return http.Header{chainAlgorithmHeader: {"ECDSA_P256"}, "Content-Type": {"application/x-pem-file"}}
}

func TestP256DiscoveryAcceptsOnlyTheIssuedLiteDeviceCA(t *testing.T) {
	parent := testLiteParent(t)
	now := time.Now()
	issued := func(mutate func(*x509.Certificate), key crypto.Signer, by *liteCA) []byte {
		tmpl := liteTemplate(tenant+" Lite Device CA", 0)
		if mutate != nil {
			mutate(tmpl)
		}
		if by == nil {
			by = &parent
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: mintLiteCA(t, tmpl, key, by).cert.Raw})
	}
	good := issued(nil, nil, nil)
	roots, err := p256DiscoveryRoots(good, p256Header(), tenant)
	if err != nil || string(roots) != string(good) {
		t.Fatalf("issued Lite Device CA refused: %v", err)
	}

	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	wrongParent := mintLiteCA(t, liteTemplate("other Lite Parent CA", 1), nil, nil)
	sha384Parent := mintLiteCA(t, liteTemplate(tenant+" Lite Parent CA", 1), p384, nil)
	selfSigned := mintLiteCA(t, liteTemplate(tenant+" Lite Device CA", 0), nil, nil)
	for _, tc := range []struct {
		name string
		body []byte
		want string
	}{
		{"self-signed", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: selfSigned.cert.Raw}), "the PKI server that served it is too old"},
		{"P-384 key", issued(nil, p384, nil), "P-256 Lite Device CA"},
		{"pathLen 1", issued(func(c *x509.Certificate) { c.MaxPathLen, c.MaxPathLenZero = 1, false }, nil, nil), "pathLen 0"},
		{"no pathLen", issued(func(c *x509.Certificate) { c.MaxPathLen, c.MaxPathLenZero = -1, false }, nil, nil), "pathLen 0"},
		{"not a CA", issued(func(c *x509.Certificate) { c.IsCA, c.MaxPathLen, c.MaxPathLenZero = false, -1, false }, nil, nil), "CA certificates"},
		{"no keyCertSign", issued(func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageCRLSign }, nil, nil), "keyCertSign"},
		{"other tenant", issued(func(c *x509.Certificate) { c.Subject.CommonName = "other Lite Device CA" }, nil, nil), "Lite Device CA"},
		{"ECDSA-SHA384", issued(func(c *x509.Certificate) { c.SignatureAlgorithm = x509.ECDSAWithSHA384 }, nil, nil), "ECDSA-SHA256"},
		{"P-384 parent", issued(nil, nil, &sha384Parent), "ECDSA-SHA256"},
		{"other issuer", issued(nil, nil, &wrongParent), "Lite Parent CA"},
		{"expired", issued(func(c *x509.Certificate) { c.NotAfter = now.Add(-time.Minute) }, nil, nil), "not currently valid"},
		{"with parent", append(append([]byte{}, good...), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: parent.cert.Raw})...), "want only the Lite Device CA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := p256DiscoveryRoots(tc.body, p256Header(), tenant); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	// A supplied or firmware-pinned bundle with a self-signed Lite CA is refused too.
	if err := validateTrustBundleForProfile(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: selfSigned.cert.Raw}), TrustProfile{}); !errors.Is(err, errSelfSignedLiteCA) {
		t.Fatalf("self-signed Lite Device CA in device roots: %v", err)
	}
	operator := mintLiteCA(t, liteTemplate(tenant+" Lite Operator CA", 0), nil, nil)
	if err := validateTrustBundleForProfile(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: operator.cert.Raw}), TrustProfile{}); !errors.Is(err, errSelfSignedLiteCA) {
		t.Fatalf("self-signed Lite Operator CA in device roots: %v", err)
	}
}

// The board pins the issued Lite Device CA, which is not self-signed. Go's
// verifier accepts such a certificate as a root: a Lite leaf verifies against
// it alone, without the Lite parent.
func TestIssuedLiteDeviceCAWorksAsPinnedRoot(t *testing.T) {
	parent := testLiteParent(t)
	lite := mintLiteCA(t, liteTemplate(tenant+" Lite Device CA", 0), nil, &parent)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(7),
		Subject: pkix.Name{CommonName: deviceID}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}},
		lite.cert, leafKey.Public(), lite.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(lite.cert)
	chains, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	if err != nil || len(chains) != 1 || len(chains[0]) != 2 || !chains[0][1].Equal(lite.cert) {
		t.Fatalf("leaf did not verify against the pinned issued Lite Device CA: %v", err)
	}
	other := mintLiteCA(t, liteTemplate(tenant+" Lite Device CA", 0), nil, &parent)
	roots = x509.NewCertPool()
	roots.AddCert(other.cert)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
		t.Fatal("leaf verified against a different Lite Device CA with the same name")
	}
}
