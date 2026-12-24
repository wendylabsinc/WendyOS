package cloudunenroll

import (
	"context"
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// Assets reads the full enrollment inventory and rejects missing, duplicate or cross-tenant records.
func Assets(ctx context.Context, client cloudpbv2.AssetServiceClient, tenant string) ([]*cloudpbv2.Asset, error) {
	var devices []*cloudpbv2.Asset
	var total int32
	seen := make(map[string]bool)
	// Do not filter by compute-device or online status: an incomplete or
	// disconnected enrollment must still be revoked before resetting the board.
	for offset := int32(0); ; {
		stream, err := client.ListAssets(ctx, &cloudpbv2.ListAssetsRequest{
			OrganizationId: tenant, Offset: new(offset), Limit: new(int32(200)),
		})
		if err != nil {
			return nil, fmt.Errorf("listing cloud enrollments: %w", err)
		}
		var count int32
		for {
			response, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("listing cloud enrollments: %w", err)
			}
			asset := response.GetAsset()
			if asset == nil || asset.GetOrganizationId() != tenant {
				return nil, fmt.Errorf("cloud asset inventory contains an asset outside the selected organization")
			}
			if asset.GetId() == "" || seen[asset.GetId()] {
				return nil, fmt.Errorf("cloud asset inventory contains a missing or repeated asset ID; retry unenrollment")
			}
			seen[asset.GetId()] = true
			if len(devices) >= cloudsession.MaxAssets {
				return nil, fmt.Errorf("cloud returned more than %d assets", cloudsession.MaxAssets)
			}
			devices = append(devices, asset)
			count++
			total = max(total, response.GetTotal())
		}
		offset += count
		if count == 0 && offset < total {
			return nil, fmt.Errorf("cloud asset inventory ended before all assets were returned; retry unenrollment")
		}
		if count == 0 || offset >= total {
			return devices, nil
		}
	}
}
