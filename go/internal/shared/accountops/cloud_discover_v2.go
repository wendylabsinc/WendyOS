package accountops

import (
	"context"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func (svc Services) Assets(ctx context.Context, auth *config.AuthConfig, onlineOnly bool) ([]*cloudpbv2.Asset, error) {
	if auth == nil || len(auth.Certificates) == 0 {
		return nil, fmt.Errorf("missing Cloud identity")
	}
	identity, err := certs.ParsePrincipal(auth.Certificates[0].PrincipalURI)
	if err != nil {
		return nil, fmt.Errorf("reading cloud organization: %w", err)
	}
	conn, err := cloudsession.Dial(auth, svc.Refresh)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return cloudsession.Assets(ctx, conn, identity.TenantUUID, onlineOnly, func(ctx context.Context) (context.Context, error) {
		return cloudsession.Context(ctx, auth, svc.Refresh)
	})
}
