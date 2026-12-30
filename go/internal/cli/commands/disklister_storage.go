package commands

import (
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/hostmedia"
)

type drive = hostmedia.Drive
type StorageType = hostmedia.StorageType

const (
	StorageUnknown = hostmedia.StorageUnknown
	StorageNVMe    = hostmedia.StorageNVMe
	StorageUSB     = hostmedia.StorageUSB
)

func listAllDrives() ([]drive, error)      { return hostmedia.All(os.Stderr) }
func listExternalDrives() ([]drive, error) { return hostmedia.External(os.Stderr) }

// writersForStorage returns how many concurrent writer goroutines the seekable
// bmap writer should use for a given storage type. NVMe/SSD has real write-queue
// depth and benefits from parallel WriteAt; SD/USB media (and unknown devices,
// which are usually card readers) are serial and get slower under scattered
// concurrent writes, so they write strictly sequentially.
func writersForStorage(t StorageType) int {
	if t == StorageNVMe {
		return 4
	}
	return 1
}
