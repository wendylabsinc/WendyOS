package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
)

var downloadVMImage = downloadImage

// Mutable PR labels and URLs are not cache identities. Use the manifest's
// artifact digest, verifying both hits and downloads. Without a checksum,
// download afresh and let the caller remove the temporary file after use.
func resolveVMImage(info *imageInfo) (string, func(), error) {
	dir, err := osCacheDir()
	if err != nil {
		return "", nil, err
	}
	return resolveVMImageIn(dir, info)
}

func resolveVMImageIn(dir string, info *imageInfo) (string, func(), error) {
	return managedvm.CacheImage(dir, info, downloadVMImage, verifyVMImage)
}

func resolveVMImageContext(ctx context.Context, info *imageInfo) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	dir, err := osCacheDir()
	if err != nil {
		return "", nil, err
	}
	return managedvm.CacheImage(dir, info,
		func(info *imageInfo) (string, error) { return downloadImageContext(ctx, info) },
		func(path, digest string) error { return managedvm.VerifyImage(ctx, path, digest) })
}

func verifyVMImage(path, digest string) error {
	return managedvm.VerifyImage(context.Background(), path, digest)
}
