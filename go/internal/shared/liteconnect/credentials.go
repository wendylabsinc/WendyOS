package liteconnect

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/timeproof"
)

// RelayOptions never puts the ML-DSA primary on the Lite lane: it uses the
// explicit WENDY_LITE_OPERATOR_* override, else the session's Lite leaf,
// requesting one when missing, stale, or renew is set.
func RelayOptions(ctx context.Context, auth *config.AuthConfig, renew bool) (liteclient.RelayOptions, error) {
	options := liteclient.RelayOptions{}
	if auth == nil || len(auth.Certificates) == 0 {
		return options, fmt.Errorf("no operator certificate")
	}
	var cert config.CertificateInfo
	var err error
	if os.Getenv("WENDY_LITE_OPERATOR_CERT") != "" || os.Getenv("WENDY_LITE_OPERATOR_KEY") != "" {
		cert, err = cloudrelay.LiteOperatorIdentity(auth.Certificates[0])
	} else {
		cert, err = OperatorCertificate(ctx, auth, renew)
	}
	if err != nil {
		return options, err
	}
	leaves, err := certs.ParseCertsFromPEM([]byte(cert.PemCertificate))
	if err != nil || len(leaves) != 1 {
		return options, fmt.Errorf("invalid Lite operator certificate")
	}
	principal, ok := certs.TenantPrincipalFromCert(leaves[0])
	if !ok || principal != auth.Certificates[0].PrincipalURI {
		return options, fmt.Errorf("Lite operator certificate does not belong to the selected operator")
	}
	// The Lite authority is separate from the tenant's device PKI. Keep its
	// client presentation chain separate from the selected session's trust
	// bundle, including when pki-core issues only a Lite leaf.
	options.DeviceTrustChainPEM = auth.Certificates[0].PemCertificateChain
	if options.DeviceTrustChainPEM == "" {
		return options, fmt.Errorf("selected Cloud session has no device CA chain; run 'wendy auth login'")
	}
	options.DeviceTrustFallback = liteDeviceCAChain(auth)
	key, err := cert.PrivateKeyPEM()
	if err != nil {
		return options, err
	}
	options.SignRequest, err = cloudrelay.LitePrincipalSigner(cert.PemCertificate, []byte(key))
	if err != nil {
		return options, err
	}
	// Freeze key material with the selected certificate, so neither the
	// provider's stored identities nor an environment override can replace it.
	cert.PemPrivateKey = key
	options.OperatorIdentity = cert
	return options, nil
}

// liteDeviceCAChain loads the selected tenant's Lite Device CA chain for the
// relay, LAN and BLE verifiers; discovery caches it per PKI endpoint and tenant.
func liteDeviceCAChain(auth *config.AuthConfig) liteclient.LiteDeviceCAChain {
	return DeviceCAChainVia(auth, liteenroll.DiscoverLiteDeviceCAChain)
}

// DeviceCAChainVia freezes the session's PKI endpoint and tenant for
// discover. Tests pass their own discover: the verifier calls it from a
// prefetch goroutine that can outlive the dialing test.
func DeviceCAChainVia(auth *config.AuthConfig, discover func(ctx context.Context, pkiEndpoint, tenantID string) (string, error)) liteclient.LiteDeviceCAChain {
	pkiEndpoint, tenantID := auth.PKIEndpoint, auth.Certificates[0].TenantUUID()
	return func(ctx context.Context) (string, error) {
		return discover(ctx, pkiEndpoint, tenantID)
	}
}

// RenewMargin covers an entire Lite session. Sessions last at most 30 minutes
// and cannot outlive the operator leaf, so renew a shorter-lived leaf first.
const RenewMargin = 30 * time.Minute

// OperatorCertificate returns the session's Lite leaf, requesting a new one
// over the ML-DSA session when it is missing, expires within RenewMargin,
// or renew is set (Cloud refused the stored one).
func OperatorCertificate(ctx context.Context, auth *config.AuthConfig, renew bool) (config.CertificateInfo, error) {
	if cert, ok := SessionCertificate(auth, RenewMargin); ok && !renew {
		return cert, nil
	}
	if auth.OAuthIssuer == "" || auth.ServiceAccount != "" {
		return config.CertificateInfo{}, fmt.Errorf("Wendy Lite through Cloud needs a Lite operator certificate, which pki-core issues only to an operator login; run 'wendy auth login'")
	}
	unlock, err := cloudaccess.AcquireAuthRefreshLock(ctx)
	if err != nil {
		return config.CertificateInfo{}, err
	}
	defer unlock()
	refused := auth.LiteCertificate
	if err := cloudaccess.ReloadOAuthSession(auth); err != nil {
		return config.CertificateInfo{}, err
	}
	// Another process may have requested one while we waited for the lock.
	if cert, ok := SessionCertificate(auth, RenewMargin); ok && (!renew || auth.LiteCertificate != refused) {
		return cert, nil
	}
	err = cloudaccess.RefreshOIDCCertificate(ctx, auth, true)
	if err == nil {
		timeproof.CacheProof(ctx)
	}
	// The refresh token rotated even if issuance failed; keep it.
	if saveErr := cloudaccess.PersistOAuthSession(auth); err == nil {
		err = saveErr
	}
	if err != nil {
		return config.CertificateInfo{}, fmt.Errorf("requesting Lite operator certificate: %w", err)
	}
	// pki-core clamps the leaf to the primary's notAfter; use it even if short.
	cert, ok := SessionCertificate(auth, 0)
	if !ok {
		return config.CertificateInfo{}, fmt.Errorf("pki-core issued an unusable Lite operator certificate")
	}
	return cert, nil
}

// SessionCertificate returns the stored Lite leaf when it belongs to the
// session's operator and stays valid for at least margin, or already reaches
// the primary's notAfter (pki-core caps it there, so a new one is no longer).
// A leaf-only response is valid: the Lite authority is provisioned on the
// device, while the primary session carries our trust for device certificates.
func SessionCertificate(auth *config.AuthConfig, margin time.Duration) (config.CertificateInfo, bool) {
	if auth.LiteCertificate == "" || auth.LitePrivateKey == "" || len(auth.Certificates) == 0 {
		return config.CertificateInfo{}, false
	}
	leafPEM, chainPEM, leaf, err := cloudaccess.SplitCertificateChainPEM([]byte(auth.LiteCertificate))
	if err != nil || !time.Now().Before(leaf.NotAfter) {
		return config.CertificateInfo{}, false
	}
	if time.Until(leaf.NotAfter) <= margin {
		_, _, primary, err := cloudaccess.SplitCertificateChainPEM([]byte(auth.Certificates[0].PemCertificate))
		if err != nil || leaf.NotAfter.Before(primary.NotAfter) {
			return config.CertificateInfo{}, false
		}
	}
	principal, ok := certs.TenantPrincipalFromCert(leaf)
	if !ok || principal != auth.Certificates[0].PrincipalURI {
		return config.CertificateInfo{}, false
	}
	return config.CertificateInfo{
		PemCertificate:      leafPEM,
		PemCertificateChain: chainPEM,
		PemPrivateKey:       auth.LitePrivateKey,
		PrincipalURI:        principal,
	}, true
}
