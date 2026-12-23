package mediawrite

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"syscall"

	"github.com/diskfs/go-diskfs/backend"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
)

// A GPT image declares the size of the disk it was built for: its backup
// header sits in that disk's last sector. The Jetson NVMe image declares a
// 251 GB disk while its partitions end at 27.6 GB (the data partition grows
// on first boot), so the image's size says little about the drive it needs.
// It needs room for its partitions plus the backup GPT. A smaller drive holds
// it once the part of the image past the drive's end — only the old backup
// GPT lies there — is skipped and the GPT is rewritten for the drive's real
// size, as `sgdisk -e` does. Linux rejects a GPT whose last usable LBA lies
// past the end of the disk, so that rewrite is not optional (WDY-3974).

// imageHeadBytes is how much of an image is read to parse its primary GPT:
// the protective MBR, the header and its entries, at 512- or 4096-byte sectors.
const imageHeadBytes = 1 << 20

// gptSectorSizes are the logical sector sizes a GPT is looked for at.
var gptSectorSizes = []int64{512, 4096}

// GPT is the primary GPT read from the start of an image or a drive.
type GPT struct {
	Table      *gpt.Table
	SectorSize int64
	// DeclaredSize is the disk size the GPT was built for: the backup
	// header's LBA plus one, in bytes.
	DeclaredSize int64
	// RequiredSize is the smallest drive that holds every partition and,
	// after them, the backup partition entries and header.
	RequiredSize int64
}

// ReadGPT parses the primary GPT at the start of f. It returns nil when
// f carries none that can be rewritten for another disk size — an MBR image,
// or a GPT whose geometry go-diskfs cannot write back — and the caller then
// keeps checking the image's full size.
func ReadGPT(f backend.File) *GPT {
	for _, ss := range gptSectorSizes {
		// Whole sectors only: raw devices refuse partial-sector reads.
		hdr := make([]byte, ss)
		if _, err := f.ReadAt(hdr, ss); err != nil || string(hdr[:8]) != "EFI PART" {
			continue
		}
		return parseImageGPT(f, ss, hdr)
	}
	return nil
}

func parseImageGPT(f backend.File, ss int64, hdr []byte) *GPT {
	// go-diskfs reads the entries wherever the header points but writes them
	// back right after the header, and only as 128-byte entries that fill
	// whole sectors. Leave any other layout to the full-size check.
	entries := int64(binary.LittleEndian.Uint32(hdr[80:84]))
	if binary.LittleEndian.Uint64(hdr[24:32]) != 1 ||
		binary.LittleEndian.Uint64(hdr[72:80]) != 2 ||
		binary.LittleEndian.Uint32(hdr[84:88]) != gpt.PartitionEntrySize ||
		entries == 0 || entries*gpt.PartitionEntrySize%ss != 0 {
		return nil
	}
	table, err := gpt.Read(f, int(ss), int(ss))
	if err != nil || len(table.Partitions) == 0 {
		return nil
	}
	declaredSectors := int64(table.TotalSize() / uint64(ss))
	lastUsable := int64(table.LastDataSector())
	var lastEnd int64
	for _, p := range table.Partitions {
		lastEnd = max(lastEnd, int64(p.End))
	}
	if lastEnd > lastUsable || lastUsable >= declaredSectors-1 {
		return nil
	}
	backupSectors := entries*gpt.PartitionEntrySize/ss + 1
	return &GPT{
		Table:        table,
		SectorSize:   ss,
		DeclaredSize: declaredSectors * ss,
		RequiredSize: (lastEnd + 1 + backupSectors) * ss,
	}
}

// imageHead serves the first bytes of an image to go-diskfs, which reads a
// GPT through backend.File; only ReadAt is used.
type imageHead struct{ *bytes.Reader }

// ReadGPTBytes decodes the primary table captured from a stream.
func ReadGPTBytes(data []byte) *GPT { return ReadGPT(imageHead{bytes.NewReader(data)}) }

func (imageHead) Stat() (fs.FileInfo, error) { return nil, errors.ErrUnsupported }
func (imageHead) Close() error               { return nil }

// readImageHead reads the first imageHeadBytes of an image (fewer if it is
// shorter) and parses its GPT, which is nil when there is none or the read
// failed.
func readImageHead(r io.Reader) ([]byte, *GPT, error) {
	head := make([]byte, imageHeadBytes)
	n, err := io.ReadFull(r, head)
	head = head[:n]
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return head, nil, err
	}
	return head, ReadGPTBytes(head), nil
}

// ReadGPTFrom opens an image and parses the GPT at its start. Any
// failure yields nil, which keeps the full-size check.
func ReadGPTFrom(open func() (io.ReadCloser, error)) *GPT {
	r, err := open()
	if err != nil {
		return nil
	}
	defer r.Close()
	_, g, _ := readImageHead(r)
	return g
}

// PeekGPT parses the GPT at the start of the stream without consuming it:
// the bytes it reads are put back in front of the stream, and a read error
// is kept for the write to report.
func PeekGPT(s *diskimage.Stream) *GPT {
	head, g, err := readImageHead(s.ReadCloser)
	rest := io.Reader(s.ReadCloser)
	if err != nil {
		rest = errReader{err}
	}
	s.ReadCloser = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), rest), s.ReadCloser}
	return g
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// Fit is how an image goes onto a particular drive.
type Fit struct {
	// WriteLimit, when positive, is the drive's end: image bytes at or past
	// it are not written. Only set for a GPT image whose partitions end
	// before it.
	WriteLimit int64
	// RelocateGPT rewrites the GPT for the drive's real size once the image
	// is written.
	RelocateGPT bool
}

// CapacityError reports the byte count needed to hold a complete image
// or the last partition and the relocated backup table.
type CapacityError struct{ Required, Capacity int64 }

func (e *CapacityError) Error() string {
	return fmt.Sprintf("need %d bytes but the drive holds %d", e.Required, e.Capacity)
}

// FitImage computes the copy limit for the selected capacity. Only a
// recognized GPT permits clipping, and only beyond the last partition.
// An unknown drive size preserves the full-copy behavior.
func FitImage(imageSize int64, layout *GPT, capacity int64) (Fit, error) {
	if capacity <= 0 {
		return Fit{}, nil
	}
	required := imageSize
	if layout != nil {
		required = layout.RequiredSize
	}
	if required > capacity {
		return Fit{}, &CapacityError{Required: required, Capacity: capacity}
	}
	var fit Fit
	if layout != nil {
		if max(imageSize, layout.DeclaredSize) > capacity {
			fit.WriteLimit = capacity
		}
		fit.RelocateGPT = layout.DeclaredSize != capacity
	}
	return fit, nil
}

// LimitReader stops a sequential write at the drive's end.
func (f Fit) LimitReader(r io.Reader) io.Reader {
	if f.WriteLimit <= 0 {
		return r
	}
	return io.LimitReader(r, f.WriteLimit)
}

// SequentialTotal is how many bytes of a size-byte image a sequential write
// puts on the drive.
func (f Fit) SequentialTotal(size int64) int64 {
	if f.WriteLimit > 0 && size > f.WriteLimit {
		return f.WriteLimit
	}
	return size
}

// ClipWrites drops the part of every write at or past limit, the end of a
// drive smaller than the image; a limit of 0 writes everything. Dropped bytes
// still count as written, so a block-map write still reads and verifies them.
func ClipWrites(w io.WriterAt, limit int64) io.WriterAt {
	if limit <= 0 {
		return w
	}
	return clipWriterAt{w: w, limit: limit}
}

type clipWriterAt struct {
	w     io.WriterAt
	limit int64
}

func (c clipWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if off >= c.limit {
		return len(p), nil
	}
	if off+int64(len(p)) <= c.limit {
		return c.w.WriteAt(p, off)
	}
	if n, err := c.w.WriteAt(p[:c.limit-off], off); err != nil {
		return n, err
	}
	return len(p), nil
}

// RelocateGPT rewrites the GPT on a freshly written drive of size bytes the
// way `sgdisk -e` does: the primary header's backup LBA and last usable LBA
// move to the drive's real end, the backup entries and header are written
// there, every CRC is recomputed, and the protective MBR is resized. The
// partitions themselves are not changed. It refuses, writing nothing, when a
// partition would not fit, and does nothing when the GPT already fits.
// Every failure is terminal because the image has already been written.
func RelocateGPT(dev backend.WritableFile, size int64) error {
	if err := relocateGPT(dev, size); err != nil {
		return &StopError{Err: err}
	}
	return nil
}

func relocateGPT(dev backend.WritableFile, size int64) error {
	g := ReadGPT(dev)
	if g == nil {
		return errors.New("no GPT found at the start of the drive")
	}
	if g.RequiredSize > size {
		return &CapacityError{Required: g.RequiredSize, Capacity: size}
	}
	sectors := size / g.SectorSize
	newSize := sectors * g.SectorSize
	if g.DeclaredSize == newSize {
		return nil
	}
	// go-diskfs writes the protective MBR at a byte offset raw devices
	// refuse and truncates its size past 2 TiB; resizeProtectiveMBR does it.
	g.Table.ProtectiveMBR = false
	g.Table.Resize(uint64(newSize))
	if err := g.Table.Write(rawDeviceSync{dev}, newSize); err != nil {
		return err
	}
	if err := resizeProtectiveMBR(dev, g.SectorSize, g.DeclaredSize/g.SectorSize, sectors); err != nil {
		return fmt.Errorf("resizing the protective MBR: %w", err)
	}
	after := ReadGPT(dev)
	if after == nil || after.DeclaredSize != newSize {
		return errors.New("the rewritten GPT does not read back")
	}
	if err := after.Table.Verify(dev, uint64(newSize)); err != nil {
		return fmt.Errorf("verifying the rewritten GPT: %w", err)
	}
	return nil
}

// rawDeviceSync is the drive as go-diskfs writes the GPT to it. go-diskfs
// flushes the drive after each GPT write, but on macOS os.File.Sync is
// fcntl(F_FULLFSYNC), which raw devices (/dev/rdiskN) reject with ENOTTY.
// Their writes are unbuffered and have already reached the device, so ENOTTY
// counts as success, as for the flush after the image write; any other error
// is real, so a Linux block device is still flushed after every write.
type rawDeviceSync struct{ backend.WritableFile }

func (d rawDeviceSync) Sync() error {
	s, ok := d.WritableFile.(interface{ Sync() error })
	if !ok {
		return nil
	}
	if err := s.Sync(); err != nil && !errors.Is(err, syscall.ENOTTY) {
		return err
	}
	return nil
}

// resizeProtectiveMBR points the protective MBR's 0xEE entry at the drive's
// last sector, capped at 0xFFFFFFFF as the UEFI spec requires. An MBR whose
// 0xEE entry did not cover the image's whole declared disk (a hybrid MBR, for
// one) is left alone.
func resizeProtectiveMBR(dev interface {
	io.ReaderAt
	io.WriterAt
}, ss, oldSectors, newSectors int64) error {
	mbr := make([]byte, ss)
	if _, err := dev.ReadAt(mbr, 0); err != nil {
		return err
	}
	entry := mbr[446:462]
	if mbr[510] != 0x55 || mbr[511] != 0xAA || entry[4] != 0xEE ||
		binary.LittleEndian.Uint32(entry[12:16]) != protectiveMBRSectors(oldSectors) {
		return nil
	}
	binary.LittleEndian.PutUint32(entry[12:16], protectiveMBRSectors(newSectors))
	_, err := dev.WriteAt(mbr, 0)
	return err
}

// protectiveMBRSectors is the size field of a protective MBR on a disk of
// diskSectors sectors: every sector after LBA 0, capped at 0xFFFFFFFF.
func protectiveMBRSectors(diskSectors int64) uint32 {
	return uint32(min(diskSectors-1, 0xFFFFFFFF))
}
