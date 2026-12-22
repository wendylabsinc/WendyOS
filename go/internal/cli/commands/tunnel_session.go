package commands

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

type TunnelSession = tunnelsession.Session
type tunnelAuthorization = tunnelsession.Authorization

func carryTunnelSession(ctx, source context.Context) context.Context {
	if pin, ok := source.Value(cloudaccess.AppTunnelIdentityKey{}).(cloudaccess.AppTunnelIdentity); ok {
		ctx = context.WithValue(ctx, cloudaccess.AppTunnelIdentityKey{}, pin)
	}
	return tunnelsession.Carry(ctx, source)
}

func newTunnelAuthorization(auth *config.AuthConfig, issuer string) (*tunnelAuthorization, error) {
	snapshot := *auth
	snapshot.Certificates = append([]config.CertificateInfo(nil), auth.Certificates...)
	auth = &snapshot
	sign, err := tunnelPrincipalSigner(auth)
	if err != nil {
		return nil, err
	}
	conn, err := dialCloudGRPC(auth)
	if err != nil {
		return nil, err
	}
	return &tunnelAuthorization{Conn: conn, Verifier: &cloudrelay.Verifier{Issuer: issuer}, Sign: sign}, nil
}

func tunnelAuthorizationFor(ctx context.Context, auth *config.AuthConfig) (*tunnelAuthorization, func(), error) {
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

func openAuthorizedTunnel(ctx context.Context, auth *config.AuthConfig, assetID, service string, flow cloudTCPFlow) (net.Conn, error) {
	// Held connections and forwards redial with the login they captured. Sign
	// with the login on disk now, renewed where possible, never an expired one.
	auth, err := currentCloudLogin(ctx, auth)
	if err != nil {
		return nil, err
	}
	entry, release, err := tunnelAuthorizationFor(ctx, auth)
	if err != nil {
		return nil, err
	}
	defer release()
	// Always request a fresh grant; cloudrelay also creates fresh tunnel keys.
	cloudCtx, err := cloudContext(ctx, auth)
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

// currentCloudLogin returns held as it is on disk now, renewed where possible.
// Any failure that leaves an expired leaf reads as one sentence, one step.
func currentCloudLogin(ctx context.Context, held *config.AuthConfig) (*config.AuthConfig, error) {
	current := *held
	if err := prepareDefaultCloudCertificate(ctx, &current); err != nil {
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

// errHeldSignInExpired stops a held connection's redial: its device mTLS
// presents the leaf captured at connect time, which the device refuses.
var errHeldSignInExpired = errors.New("this connection's sign-in expired; reconnect")
