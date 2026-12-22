package accountops

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type ProvisioningClient interface {
	IsProvisioned(context.Context, *agentpb.IsProvisionedRequest, ...grpc.CallOption) (*agentpb.IsProvisionedResponse, error)
}

type Registration func(context.Context, *config.AuthConfig, *agentpb.ProvisionedResponse, []string) error

// RegisterDeployment checks the target's enrollment and registers the apps
// using the matching saved account. Local agent sockets lack verified identity.
func (svc Services) RegisterDeployment(ctx context.Context, conn *grpcclient.AgentConnection, appIDs []string) error {
	if conn != nil && strings.HasPrefix(conn.Host, "unix:") {
		svc.report("Cloud app registration skipped (the deploy goes through the local agent socket).")
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return RegisterDeviceApps(ctx, ProvisioningService{Conn: conn}, appIDs, config.Load, svc.RegisterApps)
}

func RegisterDeviceApps(ctx context.Context, provisioning ProvisioningClient, appIDs []string,
	loadConfig func() (*config.Config, error), register Registration,
) error {
	if provisioning == nil {
		return fmt.Errorf("device provisioning service is unavailable")
	}
	response, err := provisioning.IsProvisioned(ctx, &agentpb.IsProvisionedRequest{})
	if err != nil {
		return fmt.Errorf("checking device enrollment: %w", err)
	}
	device := response.GetProvisioned()
	if device == nil {
		if response.GetNotProvisioned() == nil {
			return fmt.Errorf("device returned no enrollment status")
		}
		return nil
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	auth, err := DeploymentAuth(cfg, device)
	if err != nil {
		return err
	}
	// Compose services can share one app identity. Register it once per device.
	unique := make([]string, 0, len(appIDs))
	seen := make(map[string]bool, len(appIDs))
	for _, id := range appIDs {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	return register(ctx, auth, device, unique)
}

// Only dial an endpoint already trusted by a stored operator session. A device's
// enrollment response must never choose where we send another session's token.
func DeploymentAuth(cfg *config.Config, device *agentpb.ProvisionedResponse) (*config.AuthConfig, error) {
	if device.GetCloudHost() == "" {
		return nil, fmt.Errorf("device returned incomplete Cloud enrollment")
	}
	var tenant string
	if principal := device.GetPrincipalUri(); principal != "" {
		identity, err := certs.ParsePrincipal(principal)
		if err != nil || identity.EntityType != certs.EntityAsset || identity.TenantUUID == "" {
			return nil, fmt.Errorf("device returned invalid Cloud enrollment principal")
		}
		tenant = identity.TenantUUID
	} else if device.GetOrganizationId() <= 0 || device.GetAssetId() <= 0 {
		return nil, fmt.Errorf("device returned incomplete Cloud enrollment")
	}
	for _, entry := range cfg.Auth {
		if entry.CloudGRPC != device.GetCloudHost() {
			continue
		}
		for _, cert := range entry.Certificates {
			if tenant != "" {
				principal := cert.PrincipalURI
				if principal == "" {
					principal = cert.CertificatePrincipal()
				}
				identity, err := certs.ParsePrincipal(principal)
				if err != nil || identity.EntityType != certs.EntityUser || identity.TenantUUID != tenant || CertExpired(cert, time.Now()) {
					continue
				}
				cert.PrincipalURI = principal
			} else if cert.TenantUUID() != "" || cert.OrganizationID != int(device.GetOrganizationId()) || cert.UserID == "" || cert.AssetID != 0 {
				continue
			}
			entry.Certificates = []config.CertificateInfo{cert}
			return &entry, nil
		}
	}
	if tenant != "" {
		return nil, fmt.Errorf("no operator session for device tenant %s at %s; run 'wendy auth login' for that organization", tenant, device.GetCloudHost())
	}
	return nil, fmt.Errorf("no operator session for device organization %d at %s; run 'wendy auth login' for that organization", device.GetOrganizationId(), device.GetCloudHost())
}

func (svc Services) RegisterApps(ctx context.Context, auth *config.AuthConfig, device *agentpb.ProvisionedResponse, appIDs []string) error {
	conn, err := cloudsession.Dial(auth, svc.Refresh)
	if err != nil {
		return err
	}
	defer conn.Close()
	cloudCtx, err := cloudsession.Context(ctx, auth, svc.Refresh)
	if err != nil {
		return err
	}
	if device.GetPrincipalUri() != "" {
		return svc.registerAppsWithCloudV2(cloudCtx, conn, auth, device, appIDs)
	}
	client := cloudpb.NewAppServiceClient(conn)
	for _, id := range appIDs {
		// Keep operator-edited metadata and grants on an existing app. UpsertApp
		// is needed only when the catalog entry does not exist yet.
		app, err := client.GetApp(cloudCtx, &cloudpb.GetAppRequest{
			Id: id, OrganizationId: device.GetOrganizationId(),
		})
		if status.Code(err) == codes.NotFound {
			name := strings.TrimPrefix(id, data.CampaignAppPrefix)
			app, err = client.UpsertApp(cloudCtx, &cloudpb.UpsertAppRequest{
				Id: id, OrganizationId: device.GetOrganizationId(), Name: &name,
			})
		}
		if err != nil {
			return fmt.Errorf("registering %s: %w", id, err)
		}
		if app.GetId() != id || app.GetOrganizationId() != device.GetOrganizationId() {
			return fmt.Errorf("Cloud returned a different app identity for %s", id)
		}
		svc.report("Registered %s in Cloud Apps (organization %d).", id, device.GetOrganizationId())
		if !app.GetCanSendNotifications() {
			svc.report("Notifications for %s are disabled; an owner or admin can enable its grant in the Cloud app settings.", id)
		}
	}
	return nil
}

func CertExpired(c config.CertificateInfo, now time.Time) bool {
	leaves, _ := certs.ParseCertsFromPEM([]byte(c.PemCertificate))
	if len(leaves) == 0 {
		return false
	}
	return now.After(leaves[0].NotAfter)
}
