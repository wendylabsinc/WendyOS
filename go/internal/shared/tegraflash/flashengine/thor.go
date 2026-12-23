package flashengine

import (
	"context"
	"io"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/flashpack"
)

// RunThor flashes the prepared per-install images using the transport opened
// by the host and the device tools bundled in the verified flashpack.
func RunThor(ctx context.Context, transport Transport, fp *flashpack.Flashpack, workspace string, out io.Writer, progress func(int64, int64)) error {
	return Run(ctx, transport, Options{FlashImagesDir: workspace,
		NvddLocalPath: filepath.Join(fp.BundleDir(), "unified_flash", "tools", "flashtools", "flash", "nvdd"),
		Out:           out, Progress: progress})
}
