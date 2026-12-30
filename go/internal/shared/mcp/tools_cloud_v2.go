package mcp

import (
	"context"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// V2 inventory is scoped by the session principal. Numeric organization
// IDs would silently query organization zero for these sessions.
func (s *mcpServer) listCloudAssetsV2(ctx context.Context, auth *config.AuthConfig, filter string, onlineOnly bool) ([]*cloudpbv2.Asset, error) {
	identity, err := certs.ParsePrincipal(auth.Certificates[0].PrincipalURI)
	if err != nil {
		return nil, fmt.Errorf("reading cloud organization: %w", err)
	}
	conn, err := s.profile.dialCloudGRPC(auth)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return cloudAssetQuery(auth, filter, onlineOnly).List(ctx, conn, identity.TenantUUID)
}

// cloudAssetV2ToMap renders a v2 asset for the MCP discover tool. Per sem's
// "device ID, not asset ID" rule the identity emitted is the device id (the v2
// asset's UUID), labelled device_id, alongside device_name — never an int32
// asset id.
func cloudAssetV2ToMap(a *cloudpbv2.Asset) map[string]any {
	out := map[string]any{
		"device_id":         a.GetId(),
		"device_name":       a.GetName(),
		"organization_id":   a.GetOrganizationId(),
		"asset_type":        a.GetAssetType(),
		"is_compute_device": a.GetIsComputeDevice(),
	}
	if a.DeviceType != nil {
		out["device_type"] = a.GetDeviceType()
	}
	if a.Architecture != nil {
		out["architecture"] = a.GetArchitecture()
	}
	if a.OsVersion != nil {
		out["os_version"] = a.GetOsVersion()
	}
	return out
}
