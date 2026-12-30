package cloudsession

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

// inventoryPage can advertise an inconsistent total or ignore the requested limit.
type inventoryPage struct {
	count, total int32
}

func (p *inventoryPage) Recv() (*cloudpb.ListAssetsResponse, error) {
	if p.count == 0 {
		return nil, io.EOF
	}
	p.count--
	return &cloudpb.ListAssetsResponse{Asset: &cloudpb.Asset{}, Total: p.total}, nil
}

func TestAssetLimitAcceptsCompleteRoster(t *testing.T) {
	rows, err := collectAssets(t.Context(), AssetQuery{}, func(ctx context.Context, offset int32) (assetStream[*cloudpb.ListAssetsResponse], error) {
		return &inventoryPage{count: MaxAssets, total: MaxAssets}, nil
	})
	if err != nil || len(rows) != MaxAssets {
		t.Fatalf("at limit: %d rows, %v", len(rows), err)
	}
}

func TestAssetLimitDiscardsPartialResultsAndReleasesStream(t *testing.T) {
	var streamCtx context.Context
	rows, err := collectAssets(t.Context(), AssetQuery{}, func(ctx context.Context, offset int32) (assetStream[*cloudpb.ListAssetsResponse], error) {
		streamCtx = ctx
		return &inventoryPage{count: MaxAssets + 1, total: 1}, nil
	})
	if !errors.Is(err, ErrAssetLimit) || rows != nil || streamCtx.Err() == nil {
		t.Fatalf("oversize inventory returned %d rows, %v or left stream open", len(rows), err)
	}
}

func TestAssetPagesStopOnEmptyPageOrAuthorizationFailure(t *testing.T) {
	denied := errors.New("authorization expired")
	for _, fail := range []bool{false, true} {
		calls, pages := 0, 0
		q := AssetQuery{Authorize: func(ctx context.Context) (context.Context, error) {
			calls++
			if calls == 2 && fail {
				return nil, denied
			}
			return ctx, nil
		}}
		rows, err := collectAssets(t.Context(), q, func(ctx context.Context, offset int32) (assetStream[*cloudpb.ListAssetsResponse], error) {
			pages++
			if pages == 1 {
				return &inventoryPage{count: 2, total: 5}, nil
			}
			if pages != 2 || offset != 2 {
				t.Fatalf("page %d with offset %d", pages, offset)
			}
			return &inventoryPage{total: 5}, nil
		})
		if calls != 2 {
			t.Fatalf("authorization calls %d", calls)
		}
		if fail {
			if !errors.Is(err, denied) || pages != 1 || rows != nil {
				t.Fatalf("after denial: %d pages, %d rows, %v", pages, len(rows), err)
			}
		} else if err != nil || pages != 2 || len(rows) != 2 {
			t.Fatalf("empty page: %d pages, %d rows, %v", pages, len(rows), err)
		}
	}
}
