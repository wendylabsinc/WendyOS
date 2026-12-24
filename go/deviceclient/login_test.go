package deviceclient

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"
)

func exported(t *testing.T, tenant string) []byte {
	t.Helper()
	return exportedLeaf(t, tenant, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour))
}

func exportedLeaf(t *testing.T, tenant string, notBefore, notAfter time.Time) []byte {
	t.Helper()
	k, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse("spiffe://wendy.sh/tenant/" + tenant + "/operator/fixture")
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(22), URIs: []*url.URL{u}, NotBefore: notBefore, NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, k.Public(), k)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv}))
	jkt, err := cloudrequest.OperatorJWKThumbprint(k)
	if err != nil {
		t.Fatal(err)
	}
	claims, _ := json.Marshal(map[string]any{"cnf": map[string]string{"jkt": jkt}})
	access := "header." + base64.RawURLEncoding.EncodeToString(claims) + ".fixture"
	a := config.AuthConfig{CloudGRPC: "api.test:443", OAuthIssuer: "https://auth.test/realms/test", APIKey: access, OAuthExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339), RefreshToken: "test-refresh", DPoPPrivateKey: key, Certificates: []config.CertificateInfo{{PrincipalURI: u.String(), PemCertificate: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), PemPrivateKey: key}}}
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func TestLoginValidatesStoredRotationBeforeAdopting(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	raw := exported(t, tenant)
	if _, err := ParseLogin(raw, "22222222-2222-4222-8222-222222222222"); err == nil {
		t.Fatal("accepted wrong tenant")
	}
	login, err := ParseLogin(raw, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if !login.Due(time.Now()) {
		t.Fatal("trimmed export must renew the leaf to recover its issuer chain")
	}
	r := login.Rotation()
	r.Chain = r.Leaf
	if err := login.Adopt(r); err != nil {
		t.Fatal(err)
	}
	if login.Due(time.Now()) {
		t.Fatal("fresh credentials due")
	}
	original := login.Rotation()
	other, err := ParseLogin(exported(t, tenant), tenant)
	if err != nil {
		t.Fatal(err)
	}
	if err := login.Adopt(other.Rotation()); err == nil {
		t.Fatal("accepted another key's rotation")
	}
	wrong := original
	wrong.Access = other.Rotation().Access
	if err := login.Adopt(wrong); err == nil {
		t.Fatal("accepted another operator token")
	}
	if login.Rotation() != original {
		t.Fatal("partially applied invalid rotation")
	}
	wire, err := json.Marshal(login.Rotation())
	if err != nil || strings.Contains(string(wire), "PRIVATE KEY") {
		t.Fatal("rotation includes private key")
	}
}

func TestExportWithoutExpiryRequiresRenewal(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	var a config.AuthConfig
	if err := json.Unmarshal(exported(t, tenant), &a); err != nil {
		t.Fatal(err)
	}
	a.OAuthExpiresAt = ""
	a.Certificates[0].PemCertificateChain = a.Certificates[0].PemCertificate
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	l, err := ParseLogin(raw, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if !l.Due(time.Now()) {
		t.Fatal("unspecified expiry did not trigger renewal")
	}
	r := l.Rotation()
	r.Expires = "invalid"
	if err := l.Adopt(r); err == nil {
		t.Fatal("accepted malformed expiry")
	}
	r.Expires = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if err := l.Adopt(r); err != nil || l.Due(time.Now()) {
		t.Fatal("could not adopt renewed login", err)
	}
}

func withChain(t *testing.T, raw []byte, leafSuffix string, chain bool) []byte {
	t.Helper()
	var a config.AuthConfig
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatal(err)
	}
	c := &a.Certificates[0]
	if chain {
		c.PemCertificateChain = c.PemCertificate
	}
	c.PemCertificate += leafSuffix
	out, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestShortLivedLeafIsNotDueWhenIssued(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	issued := time.Now().Add(-time.Minute)
	l, err := ParseLogin(withChain(t, exportedLeaf(t, tenant, issued, issued.Add(time.Hour)), "", true), tenant)
	if err != nil {
		t.Fatal(err)
	}
	if l.Due(issued.Add(time.Minute)) {
		t.Fatal("a new one-hour leaf is already due")
	}
	if !l.Due(issued.Add(45 * time.Minute)) {
		t.Fatal("a one-hour leaf in its last third is not due")
	}
}

func TestBlankLineAfterLeafIsNotAChain(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	l, err := ParseLogin(withChain(t, exported(t, tenant), "\n\n", false), tenant)
	if err != nil {
		t.Fatal(err)
	}
	if !l.Due(time.Now()) || l.Rotation().Chain != "" {
		t.Fatal("blank lines after the leaf hid the missing issuer chain")
	}
}
