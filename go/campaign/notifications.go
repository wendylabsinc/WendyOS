package campaign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	legacy "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// NotificationAccess resolves Cloud credentials for the selected device only
// after a local campaign check. Register is required when enabling a grant.
type NotificationAccess struct {
	Data      agentpb.DataServiceClient
	Register  func(context.Context, string) error
	WithCloud func(context.Context, func(context.Context, grpc.ClientConnInterface, Invoke, *agentpb.ProvisionedResponse) error) error
}

// Invoke signs a Cloud mutation using credentials owned by the caller.
type Invoke func(context.Context, grpc.ClientConnInterface, string, proto.Message, proto.Message) error

func (access NotificationAccess) Set(ctx context.Context, name string, enabled bool) error {
	if name == "" || name != strings.TrimSpace(name) || len(name) > 80 {
		return errors.New("choose an existing campaign")
	}
	if access.Data == nil || access.WithCloud == nil {
		return errors.New("reconnect the original chat device")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	campaigns, err := access.Data.Campaigns(ctx, &agentpb.DataCampaignsRequest{})
	if err != nil {
		return err
	}
	found := false
	for _, campaign := range campaigns.GetCampaigns() {
		if campaign.GetName() != name {
			continue
		}
		var plan data.Campaign
		if err := json.Unmarshal(campaign.GetPlanJson(), &plan); err != nil {
			return errors.New("cannot read the campaign's notification settings")
		}
		if enabled && plan.Notify == nil {
			return errors.New("this campaign has notifications disabled; enable notifications in its settings first")
		}
		found = true
	}
	if !found {
		return errors.New("campaign no longer exists on this device")
	}
	// An existing campaign may still have the old colon-based Cloud identity.
	// Register its canonical runtime identity only after the user's grant approval.
	if enabled {
		if access.Register == nil {
			return errors.New("missing campaign registration service")
		}
		if err := access.Register(ctx, data.CampaignAppID(name)); err != nil {
			return err
		}
	}
	return access.WithCloud(ctx, func(ctx context.Context, cloud grpc.ClientConnInterface, invoke Invoke, device *agentpb.ProvisionedResponse) error {
		return SetCloudGrant(ctx, cloud, invoke, device, data.CampaignAppID(name), enabled)
	})
}

// SetCloudGrant applies the approved permission to the exact enrolled
// organization and application, checking the resulting Cloud identity.
func SetCloudGrant(ctx context.Context, conn grpc.ClientConnInterface, invoke Invoke, device *agentpb.ProvisionedResponse, id string, enabled bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if device.GetPrincipalUri() != "" {
		identity, err := certs.ParsePrincipal(device.GetPrincipalUri())
		if err != nil || identity.EntityType != certs.EntityAsset || identity.TenantUUID == "" {
			return errors.New("invalid device enrollment")
		}
		tenant := identity.TenantUUID
		client := cloudpb.NewAppServiceClient(conn)
		app, err := client.GetApp(ctx, &cloudpb.GetAppRequest{Id: id, OrganizationId: tenant})
		if err != nil {
			return fmt.Errorf("reading campaign notification permission: %w", err)
		}
		if app.GetId() != id || app.GetOrganizationId() != tenant {
			return errors.New("Cloud returned a different campaign identity")
		}
		if app.GetCanSendNotifications() == enabled {
			return nil
		}
		if invoke == nil {
			return errors.New("missing campaign signing service")
		}
		updated := new(cloudpb.App)
		err = invoke(ctx, conn, cloudpb.AppService_UpdateApp_FullMethodName,
			&cloudpb.UpdateAppRequest{Id: id, OrganizationId: tenant, CanSendNotifications: proto.Bool(enabled)}, updated)
		if err != nil {
			return fmt.Errorf("updating campaign notifications: %w", err)
		}
		if updated.GetId() != id || updated.GetOrganizationId() != tenant || updated.GetCanSendNotifications() != enabled {
			return errors.New("Cloud did not confirm the requested notification permission")
		}
		return nil
	}
	org := device.GetOrganizationId()
	if org <= 0 {
		return errors.New("invalid device organization")
	}
	client := legacy.NewAppServiceClient(conn)
	app, err := client.GetApp(ctx, &legacy.GetAppRequest{Id: id, OrganizationId: org})
	if err != nil {
		return fmt.Errorf("reading campaign notification permission: %w", err)
	}
	if app.GetId() != id || app.GetOrganizationId() != org {
		return errors.New("Cloud returned a different campaign identity")
	}
	if app.GetCanSendNotifications() == enabled {
		return nil
	}
	updated, err := client.UpdateApp(ctx, &legacy.UpdateAppRequest{Id: id, OrganizationId: org, CanSendNotifications: proto.Bool(enabled)})
	if err != nil {
		return fmt.Errorf("updating campaign notifications: %w", err)
	}
	if updated.GetId() != id || updated.GetOrganizationId() != org || updated.GetCanSendNotifications() != enabled {
		return errors.New("Cloud did not confirm the requested notification permission")
	}
	return nil
}

type Notification struct {
	Name                                       string
	Enabled, Registered, RequestsNotifications bool
}

func (access NotificationAccess) List(ctx context.Context) ([]Notification, error) {
	if access.Data == nil || access.WithCloud == nil {
		return nil, errors.New("select a device first")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	campaigns, err := access.Data.Campaigns(ctx, &agentpb.DataCampaignsRequest{})
	if err != nil {
		return nil, err
	}
	rows := make([]Notification, 0, len(campaigns.GetCampaigns()))
	for _, campaign := range campaigns.GetCampaigns() {
		var plan data.Campaign
		if err := json.Unmarshal(campaign.GetPlanJson(), &plan); err != nil {
			return nil, errors.New("cannot read campaign notification settings")
		}
		rows = append(rows, Notification{Name: campaign.GetName(), RequestsNotifications: plan.Notify != nil})
	}
	if len(rows) == 0 {
		return rows, nil
	}
	err = access.WithCloud(ctx, func(ctx context.Context, cloud grpc.ClientConnInterface, invoke Invoke, device *agentpb.ProvisionedResponse) error {
		for i := range rows {
			id := data.CampaignAppID(rows[i].Name)
			if device.GetPrincipalUri() != "" {
				identity, err := certs.ParsePrincipal(device.GetPrincipalUri())
				if err != nil || identity.EntityType != certs.EntityAsset || identity.TenantUUID == "" {
					return errors.New("invalid device enrollment")
				}
				app, err := cloudpb.NewAppServiceClient(cloud).GetApp(ctx, &cloudpb.GetAppRequest{Id: id, OrganizationId: identity.TenantUUID})
				if status.Code(err) == codes.NotFound {
					continue
				}
				if err != nil {
					return err
				}
				if app.GetId() != id || app.GetOrganizationId() != identity.TenantUUID {
					return errors.New("Cloud returned a different campaign identity")
				}
				rows[i].Enabled, rows[i].Registered = app.GetCanSendNotifications(), true
			} else {
				app, err := legacy.NewAppServiceClient(cloud).GetApp(ctx, &legacy.GetAppRequest{Id: id, OrganizationId: device.GetOrganizationId()})
				if status.Code(err) == codes.NotFound {
					continue
				}
				if err != nil {
					return err
				}
				if app.GetId() != id || app.GetOrganizationId() != device.GetOrganizationId() {
					return errors.New("Cloud returned a different campaign identity")
				}
				rows[i].Enabled, rows[i].Registered = app.GetCanSendNotifications(), true
			}
		}
		return nil
	})
	return rows, err
}
