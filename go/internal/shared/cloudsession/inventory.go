package cloudsession

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

const MaxAssets = 10_000

// Assets fetches complete inventory for one tenant. A caller with per-call
// credentials on conn can omit authorize. Other callers supply a fresh
// context for each page, retaining control over rotation and persistence.
func Assets(ctx context.Context, conn grpc.ClientConnInterface, tenant string, onlineOnly bool, authorize func(context.Context) (context.Context, error)) ([]*cloudpbv2.Asset, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // Also release the stream if the server exceeds MaxAssets.
	client := cloudpbv2.NewAssetServiceClient(conn)
	assets := make([]*cloudpbv2.Asset, 0)
	const pageSize = 200
	for offset := int32(0); ; {
		req := &cloudpbv2.ListAssetsRequest{
			OrganizationId:  tenant,
			IsComputeDevice: new(true),
			Offset:          new(offset),
			Limit:           new(int32(pageSize)),
		}
		if onlineOnly {
			req.OnlineOnly = new(true)
		}
		cloudCtx := ctx
		if authorize != nil {
			var err error
			cloudCtx, err = authorize(ctx)
			if err != nil {
				return nil, err
			}
		}
		stream, err := client.ListAssets(cloudCtx, req)
		if err != nil {
			return nil, fmt.Errorf("listing devices: %w", err)
		}
		var page, total int32
		for {
			resp, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("listing devices: %w", err)
			}
			if len(assets) >= MaxAssets {
				return nil, fmt.Errorf("cloud returned more than %d devices", MaxAssets)
			}
			assets = append(assets, resp.GetAsset())
			page++
			total = resp.GetTotal()
		}
		offset += page
		if page == 0 || offset >= total {
			return assets, nil
		}
	}
}

var (
	ErrMissing   = errors.New("no matching cloud device")
	ErrAmbiguous = errors.New("multiple matching cloud devices")
)

// Select prefers exact asset IDs, then unique display names. An empty
// selector requires a single device with a non-empty ID. The key callback returns ID and name.
func Select[T any](rows []T, selector string, key func(T) (string, string)) (int, error) {
	if selector == "" {
		switch len(rows) {
		case 0:
			return -1, ErrMissing
		case 1:
			if id, _ := key(rows[0]); id == "" {
				return -1, ErrMissing
			}
			return 0, nil
		default:
			return -1, ErrAmbiguous
		}
	}
	id := strings.TrimSpace(selector)
	match := -1
	ambiguous := false
	for i, row := range rows {
		uuid, name := key(row)
		if uuid != "" && strings.EqualFold(uuid, id) {
			return i, nil
		}
		if strings.EqualFold(name, selector) {
			ambiguous = match != -1
			match = i
		}
	}
	if ambiguous {
		return -1, ErrAmbiguous
	}
	if match == -1 {
		return -1, ErrMissing
	}
	if id, _ := key(rows[match]); id == "" {
		return -1, ErrMissing
	}
	return match, nil
}
