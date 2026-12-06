package services

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
)

func TestPostboxUsesEnrolledPlatformPath(t *testing.T) {
	device := newPBFixture(t)
	other := newPBFixture(t)
	p := device.p
	p.platformRoots = func() (*x509.CertPool, error) {
		roots := x509.NewCertPool()
		roots.AddCert(device.root)
		roots.AddCert(other.root)
		return roots, nil
	}
	// The saved ACME response has no root. A Cloud endpoint alias has no
	// effect on which platform and tenant CA this enrollment proves.
	p.UpdateIdentity("https://private-broker.example:9443", device.certPEM, device.keyPEM, device.chainPEM)
	id, _, _, _, _, err := p.identity()
	if err != nil {
		t.Fatal(err)
	}
	if len(id.anchors) != 1 || !id.anchors[0].Equal(device.tenantCA) {
		t.Fatal("operator authority must be scoped to the device's tenant CA")
	}
	if _, _, err := verifyOrgCA(device.opCA.Raw, id.anchors, device.now); err != nil {
		t.Fatalf("the sibling Operator Authority CA did not verify: %v", err)
	}
	if _, err := verifyCheckpoint(device.signedCheckpoint(device, false), id.roots, id.tenant, id.uri, 0, device.now); err != nil {
		t.Fatalf("checkpoint did not verify using the rootless enrollment: %v", err)
	}
	// The other platform is provisioned too, but this identity chains to
	// only its own root. Even including the other root in x5c grants nothing.
	_, err = verifyCheckpoint(other.signedCheckpoint(device, true), id.roots, id.tenant, id.uri, 0, device.now)
	var refusal *checkpointRefusal
	if !errors.As(err, &refusal) || refusal.code != "signature" || !strings.Contains(refusal.why, "chain to the platform root") {
		t.Fatalf("foreign checkpoint refusal = %v", err)
	}
}

func TestPostboxRejectsEnrollmentSuppliedRoot(t *testing.T) {
	device := newPBFixture(t)
	other := newPBFixture(t)
	device.p.platformRoots = other.p.platformRoots
	device.p.UpdateIdentity("api.dev.wendy.sh:443", device.certPEM, device.keyPEM, device.chainPEM+pemOf(device.root))
	id, _, _, _, _, err := device.p.identity()
	var unknown x509.UnknownAuthorityError
	if id != nil || !errors.As(err, &unknown) {
		t.Fatalf("enrollment-supplied root gave identity %v, error %v", id, err)
	}
}

// The PKI producer assigns explicit BasicConstraints to each CA tier.
// Generic X.509 validity alone does not establish the postbox CA profile.
func TestPostboxRequiresPKIIdentityHierarchy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pathLengths []int // root's children, in issuing order
	}{
		{"missing customer intermediate", []int{1, 0}},
		{"extra CA level", []int{3, 2, 1, 0}},
		{"unconstrained device CA", []int{2, 1, -1}},
		{"unconstrained tenant CA", []int{2, -1, 0}},
		{"unconstrained customer CA", []int{-1, 1, 0}},
		{"incorrect tenant CA constraint", []int{2, 2, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, key := mkCA(t, "test platform root", nil, nil)
			roots := x509.NewCertPool()
			roots.AddCert(root)
			issuer := root
			var chain []*x509.Certificate
			intermediates := x509.NewCertPool()
			for i, pathLen := range tc.pathLengths {
				issuer, key = mkCAWithPathLen(t, fmt.Sprintf("test CA %d", i), issuer, key, pathLen)
				chain = append(chain, issuer)
				intermediates.AddCert(issuer)
			}
			deviceKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			leaf := mkLeaf(t, "spiffe://wendy.sh/tenant/test/device/test", deviceKey.Public(), issuer, key)
			now := time.Now()
			if _, err := leaf.Verify(x509.VerifyOptions{
				Roots: roots, Intermediates: intermediates, CurrentTime: now,
				KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			}); err != nil {
				t.Fatalf("fixture must have a generically valid certificate path: %v", err)
			}
			selected, anchors, err := postboxTrust(leaf, chain, roots, now)
			if err == nil || selected != nil || len(anchors) != 0 {
				t.Fatalf("unexpected CA hierarchy accepted: root=%v anchors=%v err=%v", selected != nil, len(anchors), err)
			}
		})
	}
}

func TestPackagedPostboxPlatformRoots(t *testing.T) {
	roots, err := postboxPlatformRoots()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"dev.pem":  "8400e9a5a5a20122b45840cb7bba358d8871e1af7bb93327dbd8e78f9e90562d",
		"prod.pem": "df56c68a1ab885dc124454504eeb564697e448fc88665a1b529d3baf56fdb778",
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := postboxRootFiles.ReadFile("postbox-roots/" + name)
			if err != nil {
				t.Fatal(err)
			}
			chain, err := certs.ParseCertsFromPEM(raw)
			if err != nil || len(chain) != 1 {
				t.Fatalf("expected one packaged certificate: %v", err)
			}
			root := chain[0]
			sum := sha256.Sum256(root.Raw)
			if got := hex.EncodeToString(sum[:]); got != want {
				t.Fatalf("root fingerprint = %s, want %s", got, want)
			}
			if _, err := root.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: root.NotBefore, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func (f *pbFixture) signedCheckpoint(device *pbFixture, includeRoot bool) []byte {
	f.t.Helper()
	// The checkpoint signer and TSA signer are separate leaves under the
	// same intermediate. Give the checkpoint the dedicated signer EKU.
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		f.t.Fatal(err)
	}
	leaf := mkCert(f.t, &x509.Certificate{
		Subject: pkix.Name{CommonName: "checkpoint signer"}, KeyUsage: x509.KeyUsageDigitalSignature,
		UnknownExtKeyUsage: []asn1.ObjectIdentifier{oidCheckpointSignerEKU},
	}, f.tsaCA, key.Public(), f.tsaCAKey)
	chain := []string{base64.StdEncoding.EncodeToString(leaf.Raw), base64.StdEncoding.EncodeToString(f.tsaCA.Raw)}
	if includeRoot {
		chain = append(chain, base64.StdEncoding.EncodeToString(f.root.Raw))
	}
	header, err := json.Marshal(map[string]any{"alg": "ML-DSA-65", "x5c": chain})
	if err != nil {
		f.t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"v": 1, "tenant": device.tenant, "target": device.uri, "max_id": 1,
		"hash_of_head": b64urlEncode(make([]byte, sha256.Size)), "notarized_at": device.now.Format(time.RFC3339),
		"expires_at": device.now.Add(time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	input := b64urlEncode(header) + "." + b64urlEncode(body)
	signature, err := key.Sign(rand.Reader, []byte(input), &mldsa.Options{})
	if err != nil {
		f.t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]string{
		"body": b64urlEncode(body), "signature": input + "." + b64urlEncode(signature),
		"timestamp_token": b64urlEncode(f.timestamp(body, device.now)),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return raw
}
