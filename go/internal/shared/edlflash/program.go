// Package edlflash assembles first-boot images and writes Qualcomm EDL
// bundles after the caller has identified and authorized a specific board.
package edlflash

import (
	"context"
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/internal/shared/qdl"
)

// Programmer is the name of the Firehose executable inside each bundle.
const Programmer = "prog_firehose_ddr.elf"

// Board pairs each release identifier with its required silicon and storage.
// The extracted size estimate accounts for mostly zero-filled partition
// images (about 21 times the download for Dragonwing, less for UNO Q).
type Board struct {
	DeviceType      string
	MSMID           uint32
	Storage         string
	ExtractedFactor int64
}

// Several unrelated devices share an EDL USB ID. Use the hardware IDs
// from Sahara command mode to validate the board before programming.
var (
	IQ8275 = Board{"dragonwing-iq-8275", 0x002e70e1, qdl.StorageUFS, 23}
	IQ9075 = Board{"dragonwing-iq-9075", 0x002eb0e1, qdl.StorageUFS, 23}
	UnoQ   = Board{"arduino-uno-q", 0x001c80e1, qdl.StorageEMMC, 11}
)

// Start uploads the programmer on the same connection used to read the chip
// ID. Call only after verifying the target matches the selected board.
func Start(conn qdl.Conn, programmer []byte, storage string, log, detail func(string)) (*qdl.Session, error) {
	detail("uploading programmer")
	if err := qdl.UploadProgrammer(conn, Programmer, programmer, nil); err != nil {
		return nil, err
	}
	session := qdl.NewSession(conn, log)
	detail("starting programmer")
	if err := session.Configure(storage); err != nil {
		return nil, err
	}
	return session, nil
}

// Program sends every payload in descriptor order and applies GPT patches.
// Log a completed partition only after the device acknowledges its last chunk.
// Leave the device in EDL so the user can release the boot selector first.
func Program(ctx context.Context, flash *qdl.FlashPlan, session *qdl.Session, out io.Writer, detail func(string), progress func(label string) func(int64, int64)) error {
	for _, e := range flash.Programs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := session.Program(ctx, flash.Dir, e, progress(e.Label)); err != nil {
			return err
		}
		fmt.Fprintf(out, "wrote %q\n", e.Label)
	}
	detail("updating partition table")
	for _, p := range flash.Patches {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := session.Patch(p); err != nil {
			return err
		}
	}
	return nil
}

// Lookup returns the silicon and storage requirements for a supported release.
func Lookup(name string) (Board, error) {
	for _, b := range []Board{IQ8275, IQ9075, UnoQ} {
		if b.DeviceType == name {
			return b, nil
		}
	}
	return Board{}, fmt.Errorf("unsupported EDL board %q", name)
}
