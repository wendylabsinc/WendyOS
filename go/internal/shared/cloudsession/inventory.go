package cloudsession

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

// MaxAssets bounds memory even for a server that never ends a page.
const MaxAssets = 10_000
const assetPageSize int32 = 200

// ErrAssetLimit means the server returned too many rows for a complete roster.
// Never use a partial inventory to select a target by name.
var ErrAssetLimit = fmt.Errorf("cloud returned more than %d devices", MaxAssets)

// AssetQuery lists compute devices for one organization. Empty Filter and
// false OnlineOnly omit the corresponding optional fields on the wire.
type AssetQuery struct {
	Filter     string
	OnlineOnly bool
	// Authorize optionally attaches credentials to each page independently.
	// It must use the same account as the supplied connection.
	Authorize func(context.Context) (context.Context, error)
}

// Assets fetches complete inventory for one tenant. A caller with per-call
// credentials on conn can omit authorize. Other callers supply a fresh
// context for each page, retaining control over rotation and persistence.
func Assets(ctx context.Context, conn grpc.ClientConnInterface, tenant string, onlineOnly bool, authorize func(context.Context) (context.Context, error)) ([]*cloudpbv2.Asset, error) {
	return AssetQuery{OnlineOnly: onlineOnly, Authorize: authorize}.List(ctx, conn, tenant)
}

// List preserves v2 UUIDs and borrows the caller's connection.
func (q AssetQuery) List(ctx context.Context, conn grpc.ClientConnInterface, tenant string) ([]*cloudpbv2.Asset, error) {
	client := cloudpbv2.NewAssetServiceClient(conn)
	return collectAssets(ctx, q, func(ctx context.Context, offset int32) (assetStream[*cloudpbv2.ListAssetsResponse], error) {
		req := &cloudpbv2.ListAssetsRequest{
			OrganizationId: tenant, IsComputeDevice: new(true),
			Offset: new(offset), Limit: new(assetPageSize),
		}
		if q.Filter != "" {
			req.Filter = new(q.Filter)
		}
		if q.OnlineOnly {
			req.OnlineOnly = new(true)
		}
		return client.ListAssets(ctx, req)
	})
}

// ListLegacy uses the numeric organization and asset IDs of legacy sessions.
func (q AssetQuery) ListLegacy(ctx context.Context, conn grpc.ClientConnInterface, org int32) ([]*cloudpb.Asset, error) {
	client := cloudpb.NewAssetServiceClient(conn)
	rows, err := collectAssets(ctx, q, func(ctx context.Context, offset int32) (assetStream[*cloudpb.ListAssetsResponse], error) {
		req := &cloudpb.ListAssetsRequest{
			OrganizationId: org, IsComputeDevice: new(true),
			Offset: new(offset), Limit: new(assetPageSize),
		}
		if q.Filter != "" {
			req.Filter = new(q.Filter)
		}
		if q.OnlineOnly {
			req.OnlineOnly = new(true)
		}
		return client.ListAssets(ctx, req)
	})
	// Preserve the legacy nil slice for an empty roster.
	if len(rows) == 0 {
		return nil, err
	}
	return rows, err
}

type assetStream[R any] interface{ Recv() (R, error) }
type assetRow[A any] interface {
	GetAsset() A
	GetTotal() int32
}

// Both wire versions stream one response per asset. Advance by the actual
// page length because the server can return fewer rows than requested.
func collectAssets[A any, R assetRow[A]](ctx context.Context, q AssetQuery, fetch func(context.Context, int32) (assetStream[R], error)) ([]A, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // Also release the stream if the server exceeds MaxAssets.
	assets := make([]A, 0)
	for offset := int32(0); ; {
		cloudCtx := ctx
		if q.Authorize != nil {
			var err error
			cloudCtx, err = q.Authorize(ctx)
			if err != nil {
				return nil, err
			}
		}
		stream, err := fetch(cloudCtx, offset)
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
				return nil, ErrAssetLimit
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
