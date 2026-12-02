package mtls

import (
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	circlSign "github.com/cloudflare/circl/sign"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
)

func signPeerTestCertificate(t *testing.T, child, issuer *x509.Certificate, key circlSign.PrivateKey, edits ...func(*tbsCertificate)) *x509.Certificate {
	t.Helper()
	var tbs tbsCertificate
	if _, err := asn1.Unmarshal(child.RawTBSCertificate, &tbs); err != nil {
		t.Fatal(err)
	}
	tbs.Issuer = asn1.RawValue{FullBytes: issuer.RawSubject}
	// The server verifier also requires the known test device identity.
	nameDER, err := asn1.Marshal(pkix.Name{CommonName: "sh/wendy/7/42"}.ToRDNSequence())
	if err != nil {
		t.Fatal(err)
	}
	tbs.Subject = asn1.RawValue{FullBytes: nameDER}
	eku, err := buildEKUExt([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 1}, {1, 3, 6, 1, 5, 5, 7, 3, 2}})
	if err != nil {
		t.Fatal(err)
	}
	for i, ext := range tbs.Extensions {
		if ext.Id.Equal(eku.Id) {
			tbs.Extensions[i] = eku
		}
	}
	for _, edit := range edits {
		edit(&tbs)
	}
	der, err := asn1.Marshal(tbs)
	if err != nil {
		t.Fatal(err)
	}
	sig := mldsa65.Scheme().Sign(key, der, &circlSign.SignatureOpts{})
	encoded, err := asn1.Marshal(certOuter{TBSCertificate: asn1.RawValue{FullBytes: der}, SignatureAlgorithm: algID{Algorithm: oidMLDSA65}, Signature: asn1.BitString{Bytes: sig, BitLength: len(sig) * 8}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := x509.ParseCertificate(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestPeerMLDSAIntermediateChains(t *testing.T) {
	root, rootKey := buildMLDSACACert(t, pkix.Name{CommonName: "Tenant CA"}, true)
	root = signPeerTestCertificate(t, root, root, rootKey)
	issuer, issuerKey := buildMLDSACACert(t, pkix.Name{CommonName: "Device Authority"}, true)
	issuer = signPeerTestCertificate(t, issuer, root, rootKey)
	leaf := buildMLDSALeafCert(t, issuer, issuerKey)
	leaf = signPeerTestCertificate(t, leaf, issuer, issuerKey)
	now := time.Now()
	rootPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}))
	serverVerify, err := certs.BuildServerVerifyConnection(certs.ServerVerifyOpts{ChainPEM: rootPEM, ExpectedIdentity: &certs.WendyIdentity{OrgID: 7, EntityType: certs.EntityAsset, EntityID: "42"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := serverVerify(tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf, issuer}}); err != nil {
		t.Fatalf("server chain rejected: %v", err)
	}
	pool := x509.NewCertPool()
	clientVerify := buildVerifyPeerCertificate(pool, []*x509.Certificate{root}, nil, time.Time{})
	if err := clientVerify([][]byte{leaf.Raw, issuer.Raw}, nil); err != nil {
		t.Fatalf("client chain rejected: %v", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*x509.Certificate, *x509.Certificate, *x509.Certificate)
	}{
		{"expired leaf", func(l, i, r *x509.Certificate) { l.NotAfter = now.Add(-time.Minute) }},
		{"immature leaf", func(l, i, r *x509.Certificate) { l.NotBefore = now.Add(time.Hour) }},
		{"wrong leaf usage", func(l, i, r *x509.Certificate) { l.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning} }},
		{"expired issuer", func(l, i, r *x509.Certificate) { i.NotAfter = now.Add(-time.Minute) }},
		{"non CA issuer", func(l, i, r *x509.Certificate) { i.IsCA = false }},
		{"issuer cannot sign", func(l, i, r *x509.Certificate) { i.KeyUsage = x509.KeyUsageDigitalSignature }},
		{"issuer wrong usage", func(l, i, r *x509.Certificate) { i.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning} }},
		{"path too long", func(l, i, r *x509.Certificate) { r.MaxPathLen = 0; r.MaxPathLenZero = true }},
		{"critical extension", func(l, i, r *x509.Certificate) { i.UnhandledCriticalExtensions = []asn1.ObjectIdentifier{{1, 2, 3, 4}} }},
		{"name constraints", func(l, i, r *x509.Certificate) {
			i.Extensions = append(append([]pkix.Extension{}, i.Extensions...), pkix.Extension{Id: asn1.ObjectIdentifier{2, 5, 29, 30}})
		}},
		{"wrong issuer signature", func(l, i, r *x509.Certificate) {
			i.Signature = append([]byte(nil), i.Signature...)
			i.Signature[0] ^= 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, i, r := *leaf, *issuer, *root
			tc.change(&l, &i, &r)
			if err := certs.VerifyPeerCertificateChain(&l, []*x509.Certificate{&i}, []*x509.Certificate{&r}, x509.ExtKeyUsageClientAuth, now, now); err == nil {
				t.Fatal("invalid chain accepted")
			}
		})
	}
	otherRoot, _ := buildMLDSACACert(t, pkix.Name{CommonName: "Untrusted"}, true)
	if err := certs.VerifyPeerCertificateChain(leaf, []*x509.Certificate{issuer, root}, []*x509.Certificate{otherRoot}, x509.ExtKeyUsageClientAuth, now, now); err == nil {
		t.Fatal("peer-supplied root became trusted")
	}
	if err := serverVerify(tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}); err == nil {
		t.Fatal("missing issuer accepted")
	}
}

// The client-certificate verifiers build paths with a bounded number of
// signature checks: a chain needing more is a final rejection, and ordinary
// ML-DSA chains still verify.
func TestPeerVerifierBoundedSignatureChecks(t *testing.T) {
	root := testCA(t, "Tenant CA", nil, true)
	t.Run("limit", func(t *testing.T) {
		// Each level holds several issuers sharing one subject and key; the top
		// level's issuer is not presented.
		parent := testCA(t, "not presented", nil, true)
		var issuers [][]byte
		for level := range 5 {
			key, err := mldsa.GenerateKey(mldsa.MLDSA65())
			if err != nil {
				t.Fatal(err)
			}
			var issued *testIssuer
			for range 3 {
				issued = issueTestCert(t, &x509.Certificate{Subject: pkix.Name{CommonName: fmt.Sprint("level ", level)}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, parent, key.PublicKey(), key)
				issuers = append(issuers, issued.cert.Raw)
			}
			parent = issued
		}
		chain := slices.Concat(testLeaf(t, parent, true, "", nil)[:1], issuers)
		meshErr, generalErr := verifyBoth(t, testChainPEM(root), chain)
		for name, err := range map[string]error{"mesh": meshErr, "general": generalErr} {
			if !errors.Is(err, certs.ErrSignatureCheckLimit) || certs.IsIssuerPathError(err) {
				t.Errorf("%s verifier: %v", name, err)
			}
		}
	})
	// An empty standard pool sends these chains through the shared path
	// builder even on Go versions that verify ML-DSA natively.
	verify := func(chain [][]byte, roots ...*x509.Certificate) error {
		return buildVerifyPeerCertificate(x509.NewCertPool(), roots, nil, time.Time{})(chain, nil)
	}
	t.Run("intermediate", func(t *testing.T) {
		chain := testLeaf(t, testCA(t, "Device Authority", root, true), true, "", nil)
		if err := verify(chain, root.cert); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("same-subject trust anchors", func(t *testing.T) {
		rotated := testCA(t, "Tenant CA", nil, true)
		chain := testLeaf(t, testCA(t, "Device Authority", rotated, true), true, "", nil)
		for _, roots := range [][]*x509.Certificate{{root.cert, rotated.cert}, {rotated.cert, root.cert}} {
			if err := verify(chain, roots...); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestDirectMLDSAChainsEnforcePolicy(t *testing.T) {
	critical := func(tbs *tbsCertificate) {
		tbs.Extensions = append(tbs.Extensions, pkix.Extension{Id: asn1.ObjectIdentifier{1, 2, 3, 4}, Critical: true, Value: []byte{5, 0}})
	}
	for _, target := range []string{"valid", "leaf", "issuer"} {
		t.Run(target, func(t *testing.T) {
			root, key := buildMLDSACACert(t, pkix.Name{CommonName: "root"}, true)
			root = signPeerTestCertificate(t, root, root, key)
			if target == "issuer" {
				root = signPeerTestCertificate(t, root, root, key, critical)
			}
			leaf := buildMLDSALeafCert(t, root, key)
			var edits []func(*tbsCertificate)
			if target == "leaf" {
				edits = append(edits, critical)
			}
			leaf = signPeerTestCertificate(t, leaf, root, key, edits...)
			// An empty standard pool forces the client callback through its
			// custom verifier even on Go versions with native ML-DSA support.
			client := buildVerifyPeerCertificate(x509.NewCertPool(), []*x509.Certificate{root}, nil, time.Time{})
			clientErr := client([][]byte{leaf.Raw}, nil)
			rootPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}))
			server, err := certs.BuildServerVerifyConnection(certs.ServerVerifyOpts{ChainPEM: rootPEM, ExpectedIdentity: &certs.WendyIdentity{OrgID: 7, EntityType: certs.EntityAsset, EntityID: "42"}})
			if err != nil {
				t.Fatal(err)
			}
			serverErr := server(tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}})
			for name, err := range map[string]error{"client": clientErr, "server": serverErr} {
				if (err == nil) != (target == "valid") {
					t.Fatalf("%s result for %s chain: %v", name, target, err)
				}
			}
		})
	}
}

func TestTLSKeyPairRetainsUnsupportedMLDSARoot(t *testing.T) {
	root, _ := buildMLDSACACert(t, pkix.Name{CommonName: "unsupported root"}, true)
	if root.CheckSignatureFrom(root) == nil {
		t.Skip("native verifier now proves this root self-signed")
	}
	leafPEM, keyPEM := testLeafCertificate(t, "leaf")
	chainPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}))
	pair, err := certs.TLSKeyPair(leafPEM, chainPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if len(pair.Certificate) != 2 {
		t.Fatal("unsupported ML-DSA root was omitted")
	}
}
