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
