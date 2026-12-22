package providers

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/liteconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// ResolveLiteBLESelector reads metadata from a selected BLE address.
func ResolveLiteBLESelector(ctx context.Context, selector string) (models.ExternalDevice, bool, error) {
	return liteconnect.ResolveLiteBLESelector(ctx, selector)
}
