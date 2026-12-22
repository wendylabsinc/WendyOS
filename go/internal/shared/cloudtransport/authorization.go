package cloudtransport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

func newTunnelAuthorization(auth *config.AuthConfig, issuer string) (*tunnelsession.Authorization, error) {
	snapshot := *auth
	snapshot.Certificates = append([]config.CertificateInfo(nil), auth.Certificates...)
	auth = &snapshot
	sign, err := PrincipalSigner(auth)
	if err != nil {
		return nil, err
	}
	conn, err := cloudsession.Dial(auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, err
	}
	return &tunnelsession.Authorization{Conn: conn, Verifier: &cloudrelay.Verifier{Issuer: issuer}, Sign: sign}, nil
}

// AuthorizationFor returns the authenticated tunnel control channel and its release function.
func AuthorizationFor(ctx context.Context, auth *config.AuthConfig) (*tunnelsession.Authorization, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	issuer, err := cloudrelay.Issuer(auth.CloudGRPC, os.Getenv("WENDY_CLOUD_GRANT_ISSUER"))
	if err != nil {
		return nil, nil, err
	}
	cache := os.Getenv("WENDY_TUNNEL_SIGNING_CERT") == "" && os.Getenv("WENDY_TUNNEL_SIGNING_KEY") == ""
	return tunnelsession.Acquire(ctx, auth, issuer, cache, newTunnelAuthorization)
}

func (c Client) openAuthorizedTunnel(ctx context.Context, auth *config.AuthConfig, assetID, service string, flow cloudrelay.TCPFlow) (net.Conn, error) {
	// Held connections and forwards redial with the login they captured. Sign
	// with the login on disk now, renewed where possible, never an expired one.
	auth, err := c.CurrentLogin(ctx, auth)
	if err != nil {
		return nil, err
	}
	entry, release, err := AuthorizationFor(ctx, auth)
	if err != nil {
		return nil, err
	}
	defer release()
	// Always request a fresh grant; cloudrelay also creates fresh tunnel keys.
	cloudCtx, err := cloudsession.Context(ctx, auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, err
	}
	open := cloudrelay.OpenTCP
	switch {
	case flow.Mux:
		open = cloudrelay.OpenRawTCP
	case flow.HalfClose:
		open = cloudrelay.OpenTCPWithHalfClose
	}
	return open(ctx, cloudCtx, entry.Conn, entry.Verifier, assetID, service, entry.Sign)
}

// CurrentLogin returns held as it is on disk now, renewed where possible.
// Any failure that leaves an expired leaf reads as one sentence, one step.
func (c Client) CurrentLogin(ctx context.Context, held *config.AuthConfig) (*config.AuthConfig, error) {
	prepare := c.Prepare
	if prepare == nil {
		prepare = cloudaccess.PrepareDefaultCloudCertificate
	}
	current := *held
	if err := prepare(ctx, &current); err != nil {
		if errors.Is(err, cloudaccess.ErrCertExpired) || leafExpired(current.Certificates) {
			return nil, fmt.Errorf("%w; run 'wendy auth login' to sign in again", cloudaccess.ErrCertExpired)
		}
		return nil, err
	}
	return &current, nil
}

func leafExpired(certificates []config.CertificateInfo) bool {
	if len(certificates) == 0 {
		return false
	}
	notAfter, err := cloudaccess.LeafNotAfterFn(certificates[0].PemCertificate)
	return err == nil && cloudaccess.TimeNowFn().After(notAfter)
}

// ErrHeldSignInExpired stops a held connection's redial: its device mTLS
// presents the leaf captured at connect time, which the device refuses.
var ErrHeldSignInExpired = errors.New("this connection's sign-in expired; reconnect")

// PrincipalSigner verifies the operator credentials before signing. Tunnel request signatures use the primary operator identity. An explicitly
// supplied signing pair must belong to the active session's operator principal.
func PrincipalSigner(auth *config.AuthConfig) (func([]byte) ([]byte, error), error) {
	return configuredTunnelSigner(auth, cloudrelay.PrincipalSigner)
}

func configuredTunnelSigner(auth *config.AuthConfig, signer func(string, []byte) (func([]byte) ([]byte, error), error)) (func([]byte) ([]byte, error), error) {
	if len(auth.Certificates) == 0 {
		return nil, fmt.Errorf("no operator certificate")
	}
	cert := auth.Certificates[0]
	certPath, keyPath := os.Getenv("WENDY_TUNNEL_SIGNING_CERT"), os.Getenv("WENDY_TUNNEL_SIGNING_KEY")
	if certPath == "" && keyPath == "" {
		key, err := cert.PrivateKeyPEM()
		if err != nil {
			return nil, err
		}
		return signer(cert.PemCertificate, []byte(key))
	}
	if certPath == "" || keyPath == "" {
		return nil, fmt.Errorf("set both WENDY_TUNNEL_SIGNING_CERT and WENDY_TUNNEL_SIGNING_KEY")
	}
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("reading tunnel signing certificate: %w", err)
	}
	leafPEM, err := certs.LeafCertificatePEM(string(certPEM))
	if err != nil {
		return nil, err
	}
	leaves, err := certs.ParseCertsFromPEM([]byte(leafPEM))
	if err != nil || len(leaves) != 1 {
		return nil, fmt.Errorf("invalid tunnel signing certificate")
	}
	principal, ok := certs.TenantPrincipalFromCert(leaves[0])
	if !ok || principal != cert.PrincipalURI {
		return nil, fmt.Errorf("tunnel signing certificate does not belong to the logged-in operator")
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("reading tunnel signing key: %w", err)
	}
	defer clear(key)
	return signer(leafPEM, key)
}
