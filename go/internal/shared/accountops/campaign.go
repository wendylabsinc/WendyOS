package accountops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/campaign"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func (svc Services) CampaignRegistration(conn *grpcclient.AgentConnection) func(context.Context, string) error {
	return func(ctx context.Context, app string) error {
		if conn != nil && strings.HasPrefix(conn.Host, "unix:") {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := RegisterDeviceApps(ctx, ProvisioningService{Conn: conn}, []string{app}, config.Load, svc.RegisterApps); err != nil {
			return fmt.Errorf("registering deployment with Cloud: %w", err)
		}
		return nil
	}
}

func SignedCampaignCall(auth *config.AuthConfig) campaign.Invoke {
	return func(ctx context.Context, c grpc.ClientConnInterface, method string, req, reply proto.Message) error {
		return cloudrequest.Invoke(ctx, c, auth, method, req, reply)
	}
}

func (svc Services) CampaignNotifications(conn *grpcclient.AgentConnection) campaign.NotificationAccess {
	if conn == nil {
		return campaign.NotificationAccess{}
	}
	return campaign.NotificationAccess{
		Data: conn.DataService, Register: svc.CampaignRegistration(conn),
		WithCloud: func(ctx context.Context, action func(context.Context, grpc.ClientConnInterface, campaign.Invoke, *agentpb.ProvisionedResponse) error) error {
			return svc.WithCampaignCloud(ctx, conn, func(ctx context.Context, c grpc.ClientConnInterface, auth *config.AuthConfig, d *agentpb.ProvisionedResponse) error {
				return action(ctx, c, SignedCampaignCall(auth), d)
			})
		},
	}
}

func (svc Services) EnableCampaignNotifications(ctx context.Context, conn *grpcclient.AgentConnection, name string) error {
	return svc.CampaignNotifications(conn).Set(ctx, name, true)
}

func (svc Services) WithCampaignCloud(ctx context.Context, conn *grpcclient.AgentConnection, action func(context.Context, grpc.ClientConnInterface, *config.AuthConfig, *agentpb.ProvisionedResponse) error) error {
	response, err := (ProvisioningService{Conn: conn}).IsProvisioned(ctx, &agentpb.IsProvisionedRequest{})
	if err != nil {
		return err
	}
	device := response.GetProvisioned()
	if device == nil {
		return errors.New("this device must be enrolled in Wendy Cloud before enabling notifications")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	auth, err := DeploymentAuth(cfg, device)
	if err != nil {
		return err
	}
	cloud, err := cloudsession.Dial(auth, svc.Refresh)
	if err != nil {
		return err
	}
	defer cloud.Close()
	cloudCtx, err := cloudsession.Context(ctx, auth, svc.Refresh)
	if err != nil {
		return err
	}
	return action(cloudCtx, cloud, auth, device)
}
