package commands

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
)

func diskAvailBytes(path string) (int64, bool) { return diskimage.AvailableBytes(path) }

var vmDiskAvailBytes managedvm.DiskSpace = diskimage.AvailableBytes

func reportVMStorage(out io.Writer, path string, diskBytes int64) {
	fmt.Fprintf(out, "VM disk: %.1f GiB virtual capacity at %s", float64(diskBytes)/(1<<30), path)
	if available, ok := vmDiskAvailBytes.Available(filepath.Dir(path)); ok {
		fmt.Fprintf(out, "; %.1f GiB free on its volume", float64(available)/(1<<30))
	}
	fmt.Fprintln(out, ".")
	fmt.Fprintln(out, "Allow space for the decompressed image, any download, and later VM disk growth. Sparse files allocate space as data is written.")
}
