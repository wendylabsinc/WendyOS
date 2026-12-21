package lteverify

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/digitorus/timestamp"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	sgbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
)

// fixture is a synthetic signing setup in pki-core's deployed -ec shape: a
// P-384 root and issuing CA (the ECDSA Active CA and Compatibility CA places)
// for a P-384 signer leaf with a URI SAN and the Fulcio issuer V2 extension,
// and an ML-DSA-87 TSA root whose timestamp leaf inherits ML-DSA-87.
type fixture struct {
	rootJSON  []byte
	ca        *x509.Certificate
	caKey     *ecdsa.PrivateKey
	tsa       *x509.Certificate
	tsaKey    *mldsa.PrivateKey
	notBefore time.Time
}

type opts struct {
	uri, issuer string
	noTimestamp bool
	tsa         *fixture // timestamp from another fixture's TSA
	digestAlg   protocommon.HashAlgorithm
}

func good() opts {
	return opts{uri: SignerURI, issuer: Issuer, digestAlg: protocommon.HashAlgorithm_SHA2_384}
}

func mkCert(t *testing.T, tmpl, parent *x509.Certificate, pub any, parentKey crypto.Signer) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func p384(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func mldsa87(t *testing.T) *mldsa.PrivateKey {
	t.Helper()
	k, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	now := time.Now()
	caTmpl := func(cn string) *x509.Certificate {
		return &x509.Certificate{
			SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
			KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
		}
	}
	rootKey, caKey, tsaRootKey, tsaKey := p384(t), p384(t), mldsa87(t), mldsa87(t)
	rootTmpl := caTmpl("test root")
	rootCert := mkCert(t, rootTmpl, rootTmpl, rootKey.Public(), rootKey)
	caCert := mkCert(t, caTmpl("test issuing CA"), rootCert, caKey.Public(), rootKey)
	tsaRootTmpl := caTmpl("test TSA root")
	tsaRoot := mkCert(t, tsaRootTmpl, tsaRootTmpl, tsaRootKey.Public(), tsaRootKey)
	ekuTimeStamping, err := asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 8}})
	if err != nil {
		t.Fatal(err)
	}
	tsaLeaf := mkCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "test TSA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature,
		// RFC 3161 §2.3: the only EKU, critical.
		ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 37}, Critical: true, Value: ekuTimeStamping}},
	}, tsaRoot, tsaKey.Public(), tsaRootKey)
	if tsaLeaf.SignatureAlgorithm != x509.MLDSA87 {
		t.Fatalf("TSA leaf signed with %v, want ML-DSA-87", tsaLeaf.SignatureAlgorithm)
	}

	tr, err := root.NewTrustedRoot(root.TrustedRootMediaType01,
		[]root.CertificateAuthority{&root.FulcioCertificateAuthority{
			Root: rootCert, Intermediates: []*x509.Certificate{caCert}, URI: Issuer,
			ValidityPeriodStart: now.Add(-time.Hour), ValidityPeriodEnd: now.Add(time.Hour),
		}}, nil,
		[]root.TimestampingAuthority{&root.SigstoreTimestampingAuthority{
			Root: tsaRoot, Leaf: tsaLeaf, URI: Issuer,
			ValidityPeriodStart: now.Add(-time.Hour), ValidityPeriodEnd: now.Add(time.Hour),
		}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rootJSON, err := tr.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{rootJSON: rootJSON, ca: caCert, caKey: caKey, tsa: tsaLeaf, tsaKey: tsaKey, notBefore: now}
}

// timestamp returns an RFC 3161 response over sig: a SHA-384 imprint, signed
// with ML-DSA-87 and SHA-256 signed attributes as pki-core's TSA does
// (pki-core internal/ca/tsa.go tsaSignerHashAlg).
func (f *fixture) timestamp(t *testing.T, sig []byte) []byte {
	t.Helper()
	reqDER, err := timestamp.CreateRequest(bytes.NewReader(sig), &timestamp.RequestOptions{Hash: crypto.SHA384})
	if err != nil {
		t.Fatal(err)
	}
	req, err := timestamp.ParseRequest(reqDER)
	if err != nil {
		t.Fatal(err)
	}
	ts := timestamp.Timestamp{
		HashAlgorithm: req.HashAlgorithm, HashedMessage: req.HashedMessage,
		Time: time.Now(), Policy: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 2},
	}
	resp, err := ts.CreateResponseWithOpts(f.tsa, f.tsaKey, crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (f *fixture) sign(t *testing.T, artifact []byte, o opts) []byte {
	t.Helper()
	u, err := url.Parse(o.uri)
	if err != nil {
		t.Fatal(err)
	}
	issuerExt, err := asn1.MarshalWithParams(o.issuer, "utf8")
	if err != nil {
		t.Fatal(err)
	}
	leafKey := p384(t)
	leaf := mkCert(t, &x509.Certificate{
		SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "signer"},
		NotBefore: f.notBefore.Add(-time.Minute), NotAfter: f.notBefore.Add(10 * time.Minute),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		URIs:            []*url.URL{u},
		ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 8}, Value: issuerExt}},
	}, f.ca, leafKey.Public(), f.caKey)
	digest := sha512.Sum384(artifact)
	sig, err := ecdsa.SignASN1(rand.Reader, leafKey, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	tsData := &protobundle.TimestampVerificationData{}
	if !o.noTimestamp {
		tsa := f
		if o.tsa != nil {
			tsa = o.tsa
		}
		tsData.Rfc3161Timestamps = []*protocommon.RFC3161SignedTimestamp{{SignedTimestamp: tsa.timestamp(t, sig)}}
	}
	b, err := sgbundle.NewBundle(&protobundle.Bundle{
		MediaType: "application/vnd.dev.sigstore.bundle.v0.3+json",
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content:                   &protobundle.VerificationMaterial_Certificate{Certificate: &protocommon.X509Certificate{RawBytes: leaf.Raw}},
			TimestampVerificationData: tsData,
		},
		Content: &protobundle.Bundle_MessageSignature{MessageSignature: &protocommon.MessageSignature{
			MessageDigest: &protocommon.HashOutput{Algorithm: o.digestAlg, Digest: digest[:]},
			Signature:     sig,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := b.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestVerify(t *testing.T) {
	f, other := newFixture(t), newFixture(t)
	artifact := []byte("synthetic lte service artifact\n")
	with := func(mod func(*opts)) []byte {
		o := good()
		mod(&o)
		return f.sign(t, artifact, o)
	}
	valid := f.sign(t, artifact, good())

	if err := Verify(f.rootJSON, artifact, valid); err != nil {
		t.Fatalf("valid bundle refused: %v", err)
	}
	for name, c := range map[string]struct{ root, artifact, bundle []byte }{
		"other artifact": {f.rootJSON, []byte("tampered"), valid},
		"untrusted root": {other.rootJSON, artifact, valid},
		"no timestamp":   {f.rootJSON, artifact, with(func(o *opts) { o.noTimestamp = true })},
		"untrusted TSA":  {f.rootJSON, artifact, with(func(o *opts) { o.tsa = other })},
		"other issuer":   {f.rootJSON, artifact, with(func(o *opts) { o.issuer = "https://token.actions.githubusercontent.com" })},
		"ML-DSA signer label": {f.rootJSON, artifact, with(func(o *opts) {
			o.uri = "spiffe://wendy.sh/tenant/00000000-0000-0000-0000-000000000000/signer/wendy-lte-service"
		})},
		"tenant signer, same name": {f.rootJSON, artifact, with(func(o *opts) {
			o.uri = "spiffe://wendy.sh/tenant/11111111-1111-1111-1111-111111111111/signer/wendy-lte-service-ec"
		})},
		"URI with suffix":      {f.rootJSON, artifact, with(func(o *opts) { o.uri = SignerURI + "-x" })},
		"SHA-256 digest label": {f.rootJSON, artifact, with(func(o *opts) { o.digestAlg = protocommon.HashAlgorithm_SHA2_256 })},
		"missing root":         {nil, artifact, valid},
		"missing artifact":     {f.rootJSON, nil, valid},
		"missing bundle":       {f.rootJSON, artifact, nil},
		"garbage bundle":       {f.rootJSON, artifact, []byte(`{"mediaType":"x"}`)},
	} {
		if err := Verify(c.root, c.artifact, c.bundle); err == nil {
			t.Errorf("%s: accepted", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
}
