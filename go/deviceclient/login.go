package deviceclient

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/browserauth"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Rotation is the part of an exported login shared with other credential
// holders. It deliberately contains no signing key.
type Rotation struct {
	Access  string `json:"apiKey"`
	Expires string `json:"oauthExpiresAt"`
	Refresh string `json:"refreshToken"`
	Leaf    string `json:"pemCertificate"`
	Chain   string `json:"pemCertificateChain"`
}

// Login is owned by a single renewal coordinator. A previously created Client
// continues to use its own snapshot until its caller reconnects.
type Login struct {
	auth                     config.AuthConfig
	tenant, principal, keyID string
	notBefore, notAfter      time.Time
}

func ParseLogin(raw json.RawMessage, tenant string) (*Login, error) {
	l := &Login{tenant: tenant}
	if err := json.Unmarshal(raw, &l.auth); err != nil || len(l.auth.Certificates) == 0 {
		return nil, errors.New("invalid exported Wendy login")
	}
	c := &l.auth.Certificates[0]
	if c.PemPrivateKey == "" {
		c.PemPrivateKey = l.auth.DPoPPrivateKey
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(l.auth.DPoPPrivateKey))
	if err != nil {
		return nil, err
	}
	m, ok := key.(*mldsa.PrivateKey)
	if !ok || m.PublicKey().Parameters() != mldsa.MLDSA65() {
		return nil, errors.New("expected ML-DSA-65 Wendy login")
	}
	if _, err = tls.X509KeyPair([]byte(c.PemCertificate), []byte(c.PemPrivateKey)); err != nil {
		return nil, errors.New("operator private key does not match its certificate")
	}
	if l.keyID, err = cloudrequest.OperatorJWKThumbprint(key); err != nil {
		return nil, err
	}
	l.principal = c.PrincipalURI
	if err = l.Adopt(l.Rotation()); err != nil {
		return nil, err
	}
	return l, nil
}
func (l *Login) KeyID() string     { return l.keyID }
func (l *Login) Principal() string { return l.principal }
func (l *Login) Rotation() Rotation {
	a := l.auth
	c := a.Certificates[0]
	return Rotation{a.APIKey, a.OAuthExpiresAt, a.RefreshToken, c.PemCertificate, c.PemCertificateChain}
}
func (l *Login) Adopt(r Rotation) error {
	cert, extra := pem.Decode([]byte(r.Leaf))
	if cert == nil || cert.Type != "CERTIFICATE" {
		return errors.New("missing operator certificate")
	}
	parsed, err := x509.ParseCertificate(cert.Bytes)
	if err != nil {
		return err
	}
	uri, ok := certs.TenantPrincipalFromCert(parsed)
	if !ok || !strings.HasPrefix(uri, "spiffe://wendy.sh/tenant/"+l.tenant+"/operator/") || (l.principal != "" && l.principal != uri) {
		return errors.New("stored operator certificate has a different identity")
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(l.auth.DPoPPrivateKey))
	if err != nil {
		return err
	}
	spki, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil || !bytes.Equal(spki, parsed.RawSubjectPublicKeyInfo) {
		return errors.New("operator certificate and DPoP key differ")
	}
	// Detect a rotation from the wrong login before installing any of it.
	// Cloud verifies this token's signature and proof on each request.
	if r.Access != "" {
		parts := strings.Split(r.Access, ".")
		if len(parts) != 3 {
			return errors.New("invalid stored access token")
		}
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		var claims struct{ Cnf struct{ JKT string } }
		if err != nil || json.Unmarshal(raw, &claims) != nil || claims.Cnf.JKT != l.keyID {
			return errors.New("stored access token belongs to a different operator key")
		}
	}
	// Older exports omit the expiry. Due treats it as expired so the
	// coordinator renews before the credential is used.
	if r.Expires != "" {
		if _, err = time.Parse(time.RFC3339, r.Expires); err != nil {
			return errors.New("invalid stored token expiry")
		}
	}
	if r.Refresh == "" {
		return errors.New("missing stored refresh token")
	}
	l.principal = uri
	l.notBefore, l.notAfter = parsed.NotBefore, parsed.NotAfter
	a := &l.auth
	a.APIKey = r.Access
	a.OAuthExpiresAt = r.Expires
	a.RefreshToken = r.Refresh
	c := &a.Certificates[0]
	c.PrincipalURI = uri
	c.PemCertificate = string(pem.EncodeToMemory(cert))
	// Blank lines after the leaf are not an issuer chain.
	c.PemCertificateChain = strings.TrimSpace(string(extra) + r.Chain)
	if c.PemCertificateChain != "" {
		c.PemCertificateChain += "\n"
	}
	return nil
}

// leafDue leaves two thirds of a short-lived leaf usable, so a new leaf is
// never due as soon as it is issued.
func (l *Login) leafDue(now time.Time) bool {
	margin := min(2*time.Hour, l.notAfter.Sub(l.notBefore)/3)
	return l.auth.Certificates[0].PemCertificateChain == "" || l.notAfter.Sub(now) < margin
}
func (l *Login) Due(now time.Time) bool {
	exp, _ := time.Parse(time.RFC3339, l.auth.OAuthExpiresAt)
	return l.auth.APIKey == "" || exp.Sub(now) < 90*time.Second || l.leafDue(now)
}
func (l *Login) Renew(ctx context.Context, persist func(Rotation) error) error {
	return browserauth.RenewExported(ctx, &l.auth, l.leafDue(time.Now()), func() error {
		r := l.Rotation()
		if err := l.Adopt(r); err != nil {
			return err
		}
		return persist(r)
	})
}
func (l *Login) Client() (*Client, error) {
	return newClient(l.auth, l.tenant)
}
