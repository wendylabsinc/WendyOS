package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

type TunnelSession = tunnelsession.Session
type tunnelAuthorization = tunnelsession.Authorization

func tunnelAuthorizationFor(ctx context.Context, auth *config.AuthConfig) (*tunnelAuthorization, func(), error) {
	return cloudtransport.AuthorizationFor(ctx, auth)
}

func currentCloudLogin(ctx context.Context, held *config.AuthConfig) (*config.AuthConfig, error) {
	return cliCloudTransport().CurrentLogin(ctx, held)
}
