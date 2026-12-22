// Package cloudroster lists the signed-in account's Cloud devices and maps
// their stable selectors independently of terminal presentation and dialing.
package cloudroster

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// Roster preserves the source API's identity type. At most one slice is populated.
type Roster struct {
	Legacy []*cloudpb.Asset
	V2     []*cloudpbv2.Asset
}

// Online lists the active profile's online assets. As in CLI discovery,
// failure to cache pins does not hide a successfully fetched roster.
func Online(ctx context.Context) ([]discovery.Target, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	auth, err := config.ResolveAuth(cfg, "", nil)
	if err != nil {
		return nil, err
	}
	roster, err := List(ctx, auth, true)
	if err != nil {
		return nil, err
	}
	_ = roster.SeedPins(auth)
	return roster.targets(auth)
}

// List only reads the roster. Call SeedPins after a successful read if the
// caller intends to discover devices, unlike a miss check or unenrollment.
func List(ctx context.Context, auth *config.AuthConfig, onlineOnly bool) (Roster, error) {
	if auth == nil || len(auth.Certificates) == 0 {
		return Roster{}, errors.New("missing Cloud identity")
	}
	if auth.Certificates[0].PrincipalURI == "" {
		assets, err := LegacyAssets(ctx, auth, onlineOnly)
		return Roster{Legacy: assets}, err
	}
	assets, err := (accountops.Services{Refresh: cloudaccess.EnsureCloudAccessToken}).Assets(ctx, auth, onlineOnly)
	return Roster{V2: assets}, err
}

func (r Roster) targets(auth *config.AuthConfig) ([]discovery.Target, error) {
	result := make([]discovery.Target, 0, len(r.Legacy)+len(r.V2))
	for _, a := range r.Legacy {
		id, err := LegacySelector(auth, a)
		if err != nil {
			return nil, err
		}
		result = append(result, discovery.Target{ID: id, Selector: id, Name: a.GetName(), Transport: "Cloud", Address: a.GetIpAddress()})
	}
	for _, a := range r.V2 {
		id, err := accountops.AssetSelector(auth, a)
		if err != nil {
			return nil, err
		}
		result = append(result, discovery.Target{ID: id, Selector: id, Name: a.GetName(), Transport: "Cloud", Address: a.GetIpAddress(), Lite: accountops.IsLite(a)})
	}
	return result, nil
}

// LegacySelector qualifies a numeric asset ID by its endpoint and organization.
func LegacySelector(auth *config.AuthConfig, asset *cloudpb.Asset) (string, error) {
	if auth == nil || auth.CloudGRPC == "" || len(auth.Certificates) == 0 || auth.Certificates[0].OrganizationID <= 0 || asset.GetId() <= 0 {
		return "", errors.New("cloud selector requires a cloud endpoint, organization and asset ID")
	}
	key := (cloudsession.Selector{Endpoint: auth.CloudGRPC, OrgID: int32(auth.Certificates[0].OrganizationID), AssetID: asset.GetId()}).String()
	_, _, err := cloudsession.ParseSelector(key)
	return key, err
}

// Identity returns the certificate identity to verify for the asset key.
// A nil asset denotes a legacy numeric key. A UUID roster can bind a routing
// key to a distinct enrolled device name, also used for hostname pins.
func Identity(auth *config.AuthConfig, key string, asset *cloudpbv2.Asset) certs.WendyIdentity {
	cert := auth.Certificates[0]
	identity := certs.WendyIdentity{OrgID: int32(cert.OrganizationID), EntityType: certs.EntityAsset, EntityID: key}
	if asset != nil {
		if deviceName := asset.GetPkiDeviceName(); deviceName != "" {
			identity.EntityID = deviceName
		}
		identity.TenantUUID = cert.TenantUUID()
		identity.Principal = certs.DeviceSPIFFEURI(identity.TenantUUID, identity.EntityID)
	}
	return identity
}

// LegacyAssets loads a complete paginated roster for a numeric organization.
// Principal-based sessions must use List instead of querying organization zero.
func LegacyAssets(ctx context.Context, auth *config.AuthConfig, onlineOnly bool) ([]*cloudpb.Asset, error) {
	if auth == nil || len(auth.Certificates) == 0 || auth.Certificates[0].PrincipalURI != "" {
		return nil, errors.New("legacy Cloud roster requires a numeric organization session")
	}
	cert := auth.Certificates[0]
	cloudConn, err := cloudsession.Dial(auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, err
	}
	defer cloudConn.Close()

	assetClient := cloudpb.NewAssetServiceClient(cloudConn)

	const pageSize = 200
	var assets []*cloudpb.Asset
	for offset := int32(0); ; {
		req := &cloudpb.ListAssetsRequest{
			OrganizationId:  int32(cert.OrganizationID),
			IsComputeDevice: new(true),
			Offset:          new(offset),
			Limit:           new(int32(pageSize)),
		}
		if onlineOnly {
			req.OnlineOnly = new(true)
		}

		cloudCtx, err := cloudsession.Context(ctx, auth, cloudaccess.EnsureCloudAccessToken)
		if err != nil {
			return nil, err
		}
		stream, err := assetClient.ListAssets(cloudCtx, req)
		if err != nil {
			return nil, fmt.Errorf("listing devices: %w", err)
		}

		page := 0
		var total int32
		for {
			resp, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("listing devices: %w", err)
			}
			if len(assets) >= cloudsession.MaxAssets {
				return nil, fmt.Errorf("cloud returned more than %d devices", cloudsession.MaxAssets)
			}
			assets = append(assets, resp.GetAsset())
			page++
			total = resp.GetTotal()
		}

		offset += int32(page)
		// Done when the server reports we've seen every asset, or a page makes
		// no progress (guards against a missing/inconsistent total).
		if page == 0 || offset >= total {
			break
		}
	}
	return assets, nil
}
