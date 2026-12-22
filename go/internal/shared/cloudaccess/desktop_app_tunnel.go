package cloudaccess

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

type AppTunnelIdentityKey struct{}

type AppTunnelIdentity struct {
	Operator string
	Device   *certs.WendyIdentity
}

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

func RequireAppTunnelOperator(ctx context.Context, auth *config.AuthConfig) error {
	pin, ok := ctx.Value(AppTunnelIdentityKey{}).(AppTunnelIdentity)
	if !ok {
		return nil
	}
	if auth == nil || len(auth.Certificates) == 0 || AppTunnelOperator(&auth.Certificates[0]) != pin.Operator {
		return errors.New("Cloud app tunnel operator changed; reopen the app with the intended sign-in")
	}
	return nil
}
