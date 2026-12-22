package cloudaccess

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

type appTunnelIdentityKey struct{}

// AppTunnelIdentity records the operator and, when verified by TLS, the
// device from the original connection. Neither changes on renewal.
type AppTunnelIdentity struct {
	Operator string
	Device   *certs.WendyIdentity
}

// Context binds a renewal attempt to the original app tunnel.
func (pin AppTunnelIdentity) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, appTunnelIdentityKey{}, pin)
}

// CarryAppTunnelIdentity retains the original pin on a later transport request.
func CarryAppTunnelIdentity(ctx, source context.Context) context.Context {
	if pin, ok := source.Value(appTunnelIdentityKey{}).(AppTunnelIdentity); ok {
		return pin.Context(ctx)
	}
	return ctx
}

// RequireAppTunnelDevice rejects an asset rebound to another device.
func RequireAppTunnelDevice(ctx context.Context, device certs.WendyIdentity) error {
	pin, ok := ctx.Value(appTunnelIdentityKey{}).(AppTunnelIdentity)
	if ok && pin.Device != nil && !pin.Device.SameEntity(device) {
		return errors.New("Cloud app tunnel device identity changed; reselect the device")
	}
	return nil
}

// AppTunnelOperator identifies the user named by the operator leaf.
func AppTunnelOperator(cert *config.CertificateInfo) string {
	if cert == nil {
		return ""
	}
	leaf, err := certs.ParseStoredLeaf(cert.PemCertificate)
	if err != nil {
		return ""
	}
	id, known, err := certs.IdentityFromCert(leaf)
	if err != nil || !known || id.EntityType != certs.EntityUser {
		return ""
	}
	return id.IdentityKey()
}

// RequireAppTunnelOperator checks a reloaded account against the original
// operator before a tunnel renewal can use its credentials.
func RequireAppTunnelOperator(ctx context.Context, auth *config.AuthConfig) error {
	pin, ok := ctx.Value(appTunnelIdentityKey{}).(AppTunnelIdentity)
	if !ok {
		return nil
	}
	if auth == nil || len(auth.Certificates) == 0 || AppTunnelOperator(&auth.Certificates[0]) != pin.Operator {
		return errors.New("Cloud app tunnel operator changed; reopen the app with the intended sign-in")
	}
	return nil
}
