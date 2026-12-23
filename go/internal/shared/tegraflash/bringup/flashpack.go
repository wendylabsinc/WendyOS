package bringup

import (
	"io"

	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/flashpack"
	"github.com/wendylabsinc/wendy/go/internal/shared/tegraflash/rcm"
)

// BootOrin uploads both manifest-defined RCM phases to the selected Orin.
func BootOrin(fp *flashpack.Flashpack, device rcm.RecoveryDevice, expectedECID string, out io.Writer) error {
	order, memBCT, blob, err := flashpack.T234RCMFiles(fp)
	if err != nil {
		return err
	}
	return Run(Options{
		Dir: fp.Root, MemBCT: memBCT, Blob: blob,
		DevicePath: device.PathKey, ExpectedProduct: device.Product, ExpectedECID: expectedECID,
		SendOrder: order, Out: out,
	})
}

// BootThor uploads the manifest-defined boot chain to the selected Thor.
func BootThor(fp *flashpack.Flashpack, path, expectedECID string, out io.Writer) error {
	return Run(Options{
		Dir: fp.Stage1Dir(), MemBCT: fp.MemBCT(),
		DevicePath: path, ExpectedProduct: uint16(rcm.ProductThor), ExpectedECID: expectedECID,
		SendOrder: fp.Manifest.Stage1SendOrder, Out: out,
	})
}
