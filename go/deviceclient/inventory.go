package deviceclient

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

var (
	ErrDeviceMissing   = cloudsession.ErrMissing
	ErrDeviceAmbiguous = cloudsession.ErrAmbiguous
)

// Assets lists compute devices under the current login, without persisting
// device pins or prompting. Pass true to return only devices online now.
func (c *Client) Assets(ctx context.Context, onlineOnly bool) ([]*cloudpb.Asset, error) {
	return cloudsession.Assets(ctx, c.cloud, c.tenant, onlineOnly, nil)
}

// SelectAsset accepts an ID, a unique display name, or an empty selector for
// the only device. Use the returned ID with Agent, which independently checks
// the current enrollment binding before dialing.
func SelectAsset(rows []*cloudpb.Asset, selector string) (*cloudpb.Asset, error) {
	i, err := cloudsession.Select(rows, selector, func(a *cloudpb.Asset) (string, string) { return a.GetId(), a.GetName() })
	if err != nil {
		return nil, err
	}
	if rows[i].GetId() == "" {
		return nil, ErrDeviceMissing
	}
	return rows[i], nil
}

// Asset is the display-safe identity of a compute device. Always connect by ID
// because display names can change or be shared by multiple devices.
type Asset struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Assets refreshes the account when necessary and returns the inventory
// visible to this tenant. No account data or private enrollment metadata is
// exposed. Pass the selected ID to a new connection for identity verification.
func (a *Account) Assets(ctx context.Context, onlineOnly bool) ([]Asset, error) {
	client, err := a.Client(ctx)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	rows, err := client.Assets(ctx, onlineOnly)
	if err != nil {
		return nil, accountError(err)
	}
	return displayAssets(rows), nil
}

func displayAssets(rows []*cloudpb.Asset) []Asset {
	result := make([]Asset, 0, len(rows))
	for _, row := range rows {
		if row.GetId() != "" {
			result = append(result, Asset{ID: row.GetId(), Name: row.GetName()})
		}
	}
	return result
}
