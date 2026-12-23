package deployment

import (
	"context"
	"errors"

	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// PendingForApp reads every outstanding removal or detach across the app's
// deployments. A failed page never returns an incomplete list for review.
func (op Client) PendingForApp(ctx context.Context, appID string) ([]*cloudpb.PendingDeviceStatement, error) {
	if op.Service == nil || appID == "" {
		return nil, errors.New("missing deployment service or app ID")
	}
	return pages(func(token string) ([]*cloudpb.PendingDeviceStatement, string, error) {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		page, err := op.Service.ListPendingDeviceStatements(ctx, &cloudpb.ListPendingDeviceStatementsRequest{AppId: appID, PageToken: token})
		return page.GetStatements(), page.GetNextPageToken(), err
	})
}
