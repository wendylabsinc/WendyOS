package litesim

import (
	"context"
	"io"

	"github.com/wendylabsinc/wendy/go/internal/shared/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/litefirmware"
	"github.com/wendylabsinc/wendy/go/litebuild"
	"github.com/wendylabsinc/wendy/go/simulator"
)

// buildFirmware uses the host toolchain without invoking an interactive
// installer. A host that can request installation may supply its own builder.
func buildFirmware(ctx context.Context, opts simulator.CreateOptions) ([]byte, string, error) {
	if err := espidftoolchain.CheckEIM(ctx); err != nil {
		return nil, "", err
	}
	if err := litebuild.CheckGit(); err != nil {
		return nil, "", err
	}
	root, err := litefirmware.CacheRoot()
	if err != nil {
		return nil, "", err
	}
	dir, src, release, err := litefirmware.OpenFolder(ctx, root, io.Discard, nil, espidftoolchain.WendyLiteGitURL, opts.Nightly, opts.Version)
	if err != nil {
		return nil, "", err
	}
	defer release()
	model, err := litebuild.LoadFile(litebuild.MasterConfPath(dir))
	if err != nil {
		return nil, "", err
	}
	img, err := litefirmware.BuildSimulator(ctx, dir, model, src, opts.Profile, nil, litefirmware.CompileOptions{})
	if err != nil {
		return nil, "", err
	}
	return img.Bytes(), src.Version, nil
}
