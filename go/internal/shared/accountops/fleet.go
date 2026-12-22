package accountops

import (
	"context"

	"github.com/wendylabsinc/wendy/go/fleet"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func desktopCloudAuth(account, organization string) (*config.AuthConfig, error) {
	return cloudsession.LoadAccount(account, organization)
}

// Services applies an explicitly supplied refresh policy to saved Cloud accounts.
// Report is optional, for CLI deployment progress only.
type Services struct {
	Refresh cloudsession.RefreshAccessToken
	Report  func(string, ...any)
}

func (svc Services) report(format string, args ...any) {
	if svc.Report != nil {
		svc.Report(format, args...)
	}
}

// Fleet adapts the saved-account policy to the shared fleet operations.
func (svc Services) Fleet() fleet.Client {
	return fleet.Client{Resolve: svc.resolveFleetSession}
}
func (svc Services) resolveFleetSession(account, organization string) (*fleet.Session, error) {
	a, err := desktopCloudAuth(account, organization)
	if err != nil {
		return nil, err
	}
	tenant := ""
	if len(a.Certificates) > 0 {
		tenant = a.Certificates[0].TenantUUID()
	}
	return &fleet.Session{
		Tenant: tenant, Dashboard: a.CloudDashboard,
		WithCloud: func(ctx context.Context, call func(context.Context, grpc.ClientConnInterface) error) error {
			return cloudsession.With(ctx, a, svc.Refresh, call)
		},
		Invoke: func(ctx context.Context, c grpc.ClientConnInterface, method string, req, reply proto.Message) error {
			return cloudrequest.Invoke(ctx, c, a, method, req, reply)
		},
		Organizations: func(ctx context.Context) ([]*pb.Organization, error) { return svc.Organizations(ctx, a) },
		Assets: func(ctx context.Context, onlineOnly bool) ([]*pb.Asset, error) {
			return svc.Assets(ctx, a, onlineOnly)
		},
		Selector: func(asset *pb.Asset) (string, error) {
			return AssetSelector(a, asset)
		},
		IsLite: IsLite,
	}, nil
}
