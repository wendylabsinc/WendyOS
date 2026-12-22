package cloudaccess

import (
	"bytes"
	"context"
	"crypto"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// RequestPKIIdentityCertificate implements pki-core's operator identity wire
// contract: raw PKCS#10 body, DPoP authorization, and a leaf-first PEM chain.
// privateKeyPEM is the CSR key; key signs the DPoP proof. They differ only for
// the Lite leaf (P-256 CSR proved by the ML-DSA session). The call always goes
// through cloudrequest.HTTPClient, so sign-in and refresh both send an id.
func RequestPKIIdentityCertificate(
	ctx context.Context,
	endpoint, privateKeyPEM string,
	key crypto.Signer,
	accessToken, expectedTenant, subject string,
) (config.CertificateInfo, error) {
	if accessToken == "" {
		return config.CertificateInfo{}, fmt.Errorf("requesting pki-core identity certificate: access token is empty")
	}
	htu, err := CanonicalHTU(endpoint)
	if err != nil {
		return config.CertificateInfo{}, err
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return config.CertificateInfo{}, fmt.Errorf("invalid pki-core identity endpoint %q", endpoint)
	}
	loopback := u.Hostname() == "localhost"
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		loopback = ip.IsLoopback()
	}
	if (u.Scheme != "https" && !(u.Scheme == "http" && loopback)) ||
		u.User != nil || u.Fragment != "" || u.Path != "/v1/identity/certificate" {
		return config.CertificateInfo{}, fmt.Errorf("invalid pki-core identity endpoint %q: want HTTPS (or loopback HTTP) with path /v1/identity/certificate", endpoint)
	}
	csrPEM, err := certs.GenerateCSR([]byte(privateKeyPEM), subject, nil)
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("generating operator CSR: %w", err)
	}
	proof, err := cloudrequest.NewDPoPAccessProof(key, http.MethodPost, htu, accessToken)
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("building pki-core DPoP proof: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(csrPEM))
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("building pki-core identity request: %w", err)
	}
	req.Header.Set("Authorization", "DPoP "+accessToken)
	req.Header.Set("DPoP", proof)
	req.Header.Set("Content-Type", "application/pkcs10")
	req.Header.Set("Accept", "application/pem-certificate-chain")

	resp, err := cloudrequest.HTTPClient.Do(req)
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("calling pki-core identity endpoint %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if readErr != nil {
		return config.CertificateInfo{}, fmt.Errorf("reading pki-core identity response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(string(body))
		if resp.StatusCode == http.StatusUnauthorized {
			detail = "unauthorized (verify the realm-to-tenant mapping and PKI audience)"
		}
		return config.CertificateInfo{}, cloudrequest.Correlate(resp, fmt.Errorf("pki-core identity endpoint returned %d: %s", resp.StatusCode, detail))
	}
	if len(body) > 1<<20 {
		return config.CertificateInfo{}, fmt.Errorf("pki-core identity response exceeds 1 MiB")
	}
	leafPEM, chainPEM, leaf, err := SplitCertificateChainPEM(body)
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("parsing pki-core certificate chain: %w", err)
	}
	csrKey, err := certs.ParseSigningPrivateKeyPEM([]byte(privateKeyPEM))
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("parsing operator CSR key: %w", err)
	}
	wantPublicKey, err := x509.MarshalPKIXPublicKey(csrKey.Public())
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("encoding generated operator public key: %w", err)
	}
	gotPublicKey, err := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	if err != nil || !bytes.Equal(gotPublicKey, wantPublicKey) {
		return config.CertificateInfo{}, fmt.Errorf("pki-core returned a certificate for a different key")
	}
	principalURI, ok := certs.TenantPrincipalFromCert(leaf)
	if !ok {
		return config.CertificateInfo{}, fmt.Errorf("pki-core certificate must contain exactly one tenant SPIFFE principal")
	}
	identity, err := certs.ParsePrincipal(principalURI)
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("parsing pki-core certificate principal: %w", err)
	}
	operatorPrefix := fmt.Sprintf("spiffe://wendy.sh/tenant/%s/operator/", identity.TenantUUID)
	if !strings.HasPrefix(principalURI, operatorPrefix) || identity.EntityID != subject {
		return config.CertificateInfo{}, fmt.Errorf("pki-core returned a certificate for a different operator")
	}
	if expectedTenant != "" && identity.TenantUUID != expectedTenant {
		return config.CertificateInfo{}, fmt.Errorf("pki-core returned tenant %q while renewing tenant %q", identity.TenantUUID, expectedTenant)
	}
	if err := CheckIssuedValidity(leaf, TimeNowFn()); err != nil {
		return config.CertificateInfo{}, err
	}
	return config.CertificateInfo{
		PemCertificate:      leafPEM,
		PemCertificateChain: chainPEM,
		PemPrivateKey:       privateKeyPEM,
		PrincipalURI:        principalURI,
	}, nil
}

func SplitCertificateChainPEM(chain []byte) (string, string, *x509.Certificate, error) {
	rest := chain
	var encoded [][]byte
	var leaf *x509.Certificate
	for len(bytes.TrimSpace(rest)) > 0 {
		block, remaining := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return "", "", nil, fmt.Errorf("response contains non-certificate PEM data")
		}
		if leaf == nil {
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return "", "", nil, err
			}
			leaf = cert
		}
		encoded = append(encoded, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes}))
		rest = remaining
	}
	if leaf == nil {
		return "", "", nil, fmt.Errorf("response contains no certificate")
	}
	return string(encoded[0]), string(bytes.Join(encoded[1:], nil)), leaf, nil
}

// RefreshOIDCCertificate replays the direct pki-core flow for an existing
// OAuth session. The refresh-token family is first scoped to pki-core and then
// rotated back to the Cloud API resource. The DPoP key cannot change here:
// pki-core requires it to remain the CSR key as well. With lite set it issues
// the session's P-256 Lite leaf instead of the primary: same token and DPoP
// key, a fresh P-256 CSR key. Callers hold the auth-refresh lock throughout;
// each rotated handle is saved before further validation or issuance.
func RefreshOIDCCertificate(ctx context.Context, auth *config.AuthConfig, lite bool) error {
	if len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() == "" {
		return fmt.Errorf("stored OAuth session has no authoritative tenant certificate")
	}
	expectedTenant := auth.Certificates[0].TenantUUID()
	heldPrincipal, err := certs.ParsePrincipal(auth.Certificates[0].CertificatePrincipal())
	if err != nil {
		return fmt.Errorf("reading stored operator identity: %w", err)
	}
	refreshToken, err := auth.OAuthRefreshToken()
	if err != nil {
		return fmt.Errorf("loading OAuth refresh token: %w", err)
	}
	if refreshToken == "" {
		return SignInRefused(errors.New("the saved session has no refresh token"))
	}
	privateKeyPEM, err := auth.OAuthDPoPKey()
	if err != nil {
		return fmt.Errorf("loading OAuth DPoP key: %w", err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(privateKeyPEM))
	if err != nil {
		return fmt.Errorf("parsing OAuth DPoP key: %w", err)
	}
	thumbprint, err := OperatorJWKThumbprint(key)
	if err != nil {
		return fmt.Errorf("computing OAuth DPoP thumbprint: %w", err)
	}
	meta, err := DiscoverOIDC(ctx, auth.OAuthIssuer)
	if err != nil {
		return err
	}
	identityResource := auth.PKIResource
	if identityResource == "" {
		identityResource = DefaultPKIIdentityResource
	}
	identityEndpoint := auth.PKIEndpoint
	if identityEndpoint == "" {
		identityEndpoint = DefaultDevPKIIdentityEndpoint
	}

	identityToken, err := RefreshOIDCToken(
		ctx, key, meta, auth, auth.OAuthClientID, refreshToken, identityResource,
	)
	if err != nil {
		return fmt.Errorf("obtaining pki-core identity token: %w", err)
	}
	if identityToken.RefreshToken == "" {
		return fmt.Errorf("wendy-auth did not rotate the refresh token for pki-core enrollment")
	}
	// The old handle is consumed. Checkpoint its successor before any more
	// network work so interruption cannot leave only the spent handle on disk.
	if err := PersistRotatedOAuthToken(auth, identityToken.RefreshToken); err != nil {
		return err
	}
	tokenVerifier, err := LoadOIDCTokenVerifier(ctx, meta)
	if err != nil {
		return err
	}
	claims, err := VerifyAccessToken(tokenVerifier, identityToken.AccessToken, identityResource, thumbprint)
	if err != nil {
		return fmt.Errorf("verifying pki-core identity token: %w", err)
	}
	subject, _ := claims["sub"].(string)
	if subject == "" {
		return fmt.Errorf("pki-core identity token carries no sub claim")
	}
	if subject != heldPrincipal.EntityID {
		return fmt.Errorf("pki-core identity token identifies a different operator")
	}

	csrKeyPEM := privateKeyPEM
	if lite {
		if csrKeyPEM, err = certs.GenerateKeyPair(); err != nil {
			return err
		}
	}
	certInfo, err := RequestPKIIdentityCertificate(
		ctx, identityEndpoint, csrKeyPEM, key,
		identityToken.AccessToken, expectedTenant, subject,
	)
	if err != nil {
		return err
	}
	if lite {
		if err := CheckLiteOperatorLeaf(certInfo.PemCertificate); err != nil {
			return err
		}
	}
	if !lite {
		leaf, err := certs.ParseStoredLeaf(certInfo.PemCertificate)
		if err != nil {
			return err
		}
		margin := CertificateRenewalMargin(certInfo.PemCertificate)
		if leaf.NotAfter.Sub(TimeNowFn()) <= margin {
			return fmt.Errorf("The replacement certificate is already inside its %s renewal margin. Try again later.", margin)
		}
	}
	cloudToken, err := RefreshOIDCToken(
		ctx, key, meta, auth, auth.OAuthClientID, identityToken.RefreshToken, auth.OAuthResource,
	)
	if err != nil {
		return fmt.Errorf("restoring Cloud API token after certificate refresh: %w", err)
	}
	if cloudToken.RefreshToken != "" {
		if err := PersistRotatedOAuthToken(auth, cloudToken.RefreshToken); err != nil {
			return err
		}
	}
	cloudClaims, err := VerifyAccessToken(tokenVerifier, cloudToken.AccessToken, auth.OAuthResource, thumbprint)
	if err != nil {
		return fmt.Errorf("verifying refreshed Cloud API token: %w", err)
	}
	if cloudSubject, _ := cloudClaims["sub"].(string); cloudSubject != subject {
		return fmt.Errorf("refreshed Cloud API token identifies a different subject")
	}
	auth.APIKey = cloudToken.AccessToken
	auth.OAuthExpiresAt = time.Now().Add(time.Duration(cloudToken.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
	auth.PKIResource = identityResource
	auth.PKIEndpoint = identityEndpoint
	if lite {
		auth.LiteCertificate = certInfo.PemCertificate + certInfo.PemCertificateChain
		auth.LitePrivateKey = csrKeyPEM
	} else {
		auth.Certificates = []config.CertificateInfo{certInfo}
	}

	return nil
}

// The caller holds the auth-refresh lock. A failed checkpoint is fatal even
// when an older certificate is usable: this handle has already rotated.
func PersistRotatedOAuthToken(auth *config.AuthConfig, token string) error {
	auth.RefreshToken = token
	if err := PersistOAuthSession(auth); err != nil {
		return CertificatePersistenceError{err}
	}
	return nil
}

// CheckIssuedValidity applies the clock allowance to a certificate pki-core
// just issued, on initial sign-in and re-issue. An inverted validity interval
// is never accepted.
func CheckIssuedValidity(leaf *x509.Certificate, now time.Time) error {
	if !leaf.NotBefore.Before(leaf.NotAfter) {
		return fmt.Errorf("pki-core returned an invalid certificate validity interval")
	}
	if err := clockskew.Window("pki-core certificate", leaf.NotBefore, leaf.NotAfter, now); err != nil {
		return fmt.Errorf("%w; check this computer's clock", err)
	}
	return nil
}

const DefaultPKIIdentityResource = "https://pki.wendy.sh/identity"

const DefaultDevPKIIdentityEndpoint = "https://identity.dev.pki.wendy.sh/v1/identity/certificate"
