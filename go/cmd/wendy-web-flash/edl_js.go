//go:build js && wasm

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall/js"
	"time"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/fat32"
	"github.com/wendylabsinc/wendy/go/internal/cli/archive"
	"github.com/wendylabsinc/wendy/go/internal/cli/qdl"
)

// These are the MSM IDs in the pinned CLI's dragonwingBoards registry.
// All Qualcomm EDL targets advertise the same USB vendor and product.
var iqChipIDs = map[string]uint32{
	"dragonwing-iq-8275": 0x002e70e1,
	"dragonwing-iq-9075": 0x002eb0e1,
}

type edlPipe struct{}

func (edlPipe) Close() error { return nil }

func (edlPipe) Read(p []byte, timeout time.Duration) (int, error) {
	v, err := usb("read", len(p), timeout.Milliseconds())
	if err != nil {
		return 0, err
	}
	// The page keeps a pending bulk IN across qdl's short polling deadlines.
	if v.IsNull() || v.Length() == 0 {
		return 0, qdl.ErrTimeout
	}
	return js.CopyBytesToGo(p, v), nil
}

func (edlPipe) Write(p []byte, timeout time.Duration) (int, error) {
	b := js.Global().Get("Uint8Array").New(len(p))
	js.CopyBytesToJS(b, p)
	sent, err := usb("write", b, true, timeout.Milliseconds())
	if err != nil {
		return 0, err
	}
	// The page cannot cancel a stalled bulk OUT. It keeps the transfer queued,
	// and a retry of the same bytes waits on it, so qdl's own retries apply.
	if sent.Type() == js.TypeBoolean && !sent.Bool() {
		return 0, qdl.ErrTimeout
	}
	return len(p), nil
}

var edl struct {
	board      string
	plan       *qdl.FlashPlan
	identified bool
}

func prepareEDL(board, checksum string, size int64) error {
	edl.plan, edl.identified = nil, false
	if _, ok := iqChipIDs[board]; !ok {
		return fmt.Errorf("unknown Dragonwing board %q", board)
	}
	const bundle = "/bundle.tar.gz"
	if err := verifyArchive(bundle, checksum, size); err != nil {
		return err
	}
	status("Unpacking flash images")
	if err := archive.ExtractTarGz(bundle, "/extracted"); err != nil {
		return err
	}
	dir, err := qdl.ResolveBundleDir("/extracted")
	if err != nil {
		return err
	}
	plan, err := qdl.LoadFlashPlan(dir)
	if err != nil {
		return err
	}
	const zeros = "/zeros.bin"
	if err := os.WriteFile(zeros, make([]byte, qdl.MaxBlankBytes), 0600); err != nil {
		return err
	}
	if err := plan.Blank("data", zeros); err != nil {
		return err
	}
	edl.board, edl.plan = board, plan
	return nil
}

func identifyEDL() error {
	edl.identified = false
	if edl.plan == nil {
		return fmt.Errorf("prepare a Dragonwing bundle first")
	}
	chip, err := qdl.ReadChipID(edlPipe{})
	if err != nil {
		return fmt.Errorf("could not identify the board in EDL mode: %w", err)
	}
	if chip.MsmID != iqChipIDs[edl.board] {
		return fmt.Errorf("chip ID %#x does not match %s; check the board selection and USB cable", chip.MsmID, edl.board)
	}
	edl.identified = true
	return nil
}

func writeEDL(credential string) error {
	if !edl.identified || edl.plan == nil {
		return fmt.Errorf("identify the selected Dragonwing before flashing")
	}
	plan := edl.plan
	edl.identified, edl.plan = false, nil
	if credential == "" {
		if err := plan.Blank("config", "/zeros.bin"); err != nil {
			return err
		}
	} else if err := seedEDLConfig(plan, credential); err != nil {
		return fmt.Errorf("preparing device enrollment: %w", err)
	}

	const programmer = "prog_firehose_ddr.elf"
	prog, err := os.ReadFile(filepath.Join(plan.Dir, programmer))
	if err != nil {
		return err
	}
	status("Starting the UFS programmer")
	conn := edlPipe{}
	if err := qdl.UploadProgrammer(conn, programmer, prog, nil); err != nil {
		return err
	}
	session := qdl.NewSession(conn, nil)
	if err := session.Configure(qdl.StorageUFS); err != nil {
		return err
	}
	for _, part := range plan.Programs {
		status("Writing partition " + part.Label)
		if err := session.Program(context.Background(), plan.Dir, part, func(done, total int64) {
			js.Global().Call("flashProgress", float64(done), float64(total))
		}); err != nil {
			return err
		}
	}
	status("Updating the partition table")
	for _, patch := range plan.Patches {
		if err := session.Patch(patch); err != nil {
			return err
		}
	}
	return nil
}

// The bundle declares the config partition but ships no filesystem for it.
func seedEDLConfig(plan *qdl.FlashPlan, credential string) error {
	part, err := plan.Declared("config")
	if err != nil {
		return err
	}
	size := int64(part.SizeKB * 1024)
	const path = "/config.img"
	img, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = img.Truncate(size); err == nil {
		var volume *fat32.FileSystem
		volume, err = fat32.Create(file.New(img, false), size, 0, int64(part.SectorSize), "config", false)
		if err == nil {
			err = writeEnrollment(volume, credential)
		}
	}
	closeErr := img.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return plan.Seed("config", path)
}
