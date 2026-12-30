//go:build darwin && !ios

package media

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/partition"
	"github.com/diskfs/go-diskfs/partition/mbr"
	"github.com/wendylabsinc/wendy/go/internal/shared/fatconfig"
	"github.com/wendylabsinc/wendy/go/provision"
)

type extent struct{ start, size int64 }

// The MBR A/B layout puts config in the first logical partition. Its
// entry's starting sector is relative to the extended boot record.
func firstLogical(f io.ReaderAt, p extent) (extent, error) {
	var buf [512]byte
	if _, err := f.ReadAt(buf[:], p.start); err != nil {
		return extent{}, err
	}
	entry := buf[446:462]
	off := int64(binary.LittleEndian.Uint32(entry[8:12])) * 512
	size := int64(binary.LittleEndian.Uint32(entry[12:])) * 512
	if buf[510] != 0x55 || buf[511] != 0xaa || off == 0 || size == 0 || off+size > p.size {
		return extent{}, errors.New("invalid extended partition")
	}
	return extent{p.start + off, size}, nil
}

func configPartition(f *os.File, imageSize int64) (extent, error) {
	table, err := partition.Read(f, 512, 512)
	if err != nil {
		return extent{}, err
	}
	var config extent
	for _, entry := range table.GetPartitions() {
		p := extent{entry.GetStart(), entry.GetSize()}
		if p.start <= 0 || p.size <= 0 || p.start > imageSize-p.size {
			continue
		}
		if e, ok := entry.(*mbr.Partition); ok && (e.Type == mbr.ExtendedLBA || e.Type == mbr.ExtendedCHS || e.Type == mbr.LinuxExtended) {
			p, err = firstLogical(f, p)
			if err != nil {
				return extent{}, err
			}
		}
		// Bound temporary storage for the 256 MiB first-boot volume.
		if p.size > 512<<20 {
			continue
		}
		var b [512]byte
		if _, err := f.ReadAt(b[:], p.start); err != nil {
			return extent{}, err
		}
		if b[510] != 0x55 || b[511] != 0xaa {
			continue
		}
		label := b[43:54] // FAT16
		if b[22] == 0 && b[23] == 0 {
			label = b[71:82] // FAT32
		}
		if !strings.EqualFold(strings.TrimSpace(string(label)), "config") {
			continue
		}
		if config.size != 0 {
			return extent{}, errors.New("multiple config partitions in image")
		}
		config = p
	}
	if config.size == 0 {
		return extent{}, errors.New("no supported FAT config partition in image")
	}
	return config, nil
}

// Keep the authorized descriptor for the entire write. Working on an unlinked
// partition copy allows unaligned FAT operations without remounting a disk by
// name, and leaves no named file containing first-boot credentials.
func configure(ctx context.Context, f *os.File, imageSize int64, cfg provision.Config) error {
	p, err := configPartition(f, imageSize)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp("", "wendy-config-*")
	if err != nil {
		return err
	}
	defer tmp.Close()
	if err := os.Remove(tmp.Name()); err != nil {
		return err
	}
	if err := copySectors(ctx, tmp, io.NewSectionReader(f, p.start, p.size), p.size, nil); err != nil {
		return err
	}
	disk, err := diskfs.OpenBackend(file.New(tmp, false))
	if err != nil {
		return err
	}
	fs, err := disk.GetFilesystem(0)
	if err != nil {
		return err
	}
	if err := errors.Join(provision.Write(ctx, fatconfig.Target{FS: fs}, cfg, time.Now()), fs.Close()); err != nil {
		return err
	}
	if err := copySectors(ctx, io.NewOffsetWriter(f, p.start), io.NewSectionReader(tmp, 0, p.size), p.size, nil); err != nil {
		return err
	}
	return syncDisk(f)
}
