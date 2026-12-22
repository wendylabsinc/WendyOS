package commands

import (
	"context"
	"net/http"

	"github.com/wendylabsinc/wendy/go/internal/shared/download"
)

// Keep CLI progress and test settings independent from host transfers.
var imageDownloadPolicy = download.Default()
var (
	errDownloadStalled   = download.ErrStalled
	errRangesUnsupported = download.ErrRangesUnsupported
	errDownloadTooLarge  = download.ErrTooLarge
)

type downloadStatusError = download.StatusError
type downloadBuffer = download.Buffer

func downloadResumable(ctx context.Context, url string, dst download.Destination, maxBytes int64, progress func(downloaded, total int64)) error {
	return imageDownloadPolicy.Download(ctx, url, dst, maxBytes, progress)
}

func fetchResumable(ctx context.Context, client *http.Client, url string, dst download.Destination, start, end, size int64, progress func(offset, size int64)) error {
	return imageDownloadPolicy.FetchRange(ctx, client, url, dst, start, end, size, progress)
}
