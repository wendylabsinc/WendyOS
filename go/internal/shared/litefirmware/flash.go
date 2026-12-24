// Package litefirmware builds and configures Wendy Lite flash images for
// physical devices and the ESP emulator. It does not flash devices.
package litefirmware

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/proto"
)

const (
	TableOffset   = 0x8000
	TableMaxLen   = 0xC00 // 3 KB — max table data before MD5/terminator
	EntrySize     = 32
	EntryMagic    = uint16(0x50AA)
	EntryMagicMD5 = uint16(0xEBEB)
)

// Partition describes one entry in the ESP32 partition table.
type Partition struct {
	Type    uint8
	SubType uint8
	Offset  uint32
	Size    uint32
	Label   string
}

// Image holds a full ESP32 flash binary and exposes partition-level writes.
type Image struct {
	data []byte
}

// Load reads a flash image from path.
func Load(path string) (*Image, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading flash image: %w", err)
	}
	return &Image{data: data}, nil
}

// NewImage wraps an in-memory flash binary. The slice is copied.
func NewImage(data []byte) *Image {
	cp := make([]byte, len(data))
	copy(cp, data)
	return &Image{data: cp}
}

// Bytes returns the full flash image contents.
func (img *Image) Bytes() []byte {
	return img.data
}

// SetPartition overwrites the named partition's region with data, padding the
// remainder with 0xFF (the erased-flash value). Returns an error if the
// partition is not found in the embedded table or data exceeds its size.
func (img *Image) SetPartition(name string, data []byte) error {
	entry, err := img.FindPartition(name)
	if err != nil {
		return err
	}
	if uint64(len(data)) > uint64(entry.Size) {
		return fmt.Errorf("data (%d bytes) exceeds partition %q size (%d bytes)", len(data), name, entry.Size)
	}
	end := uint64(entry.Offset) + uint64(entry.Size)
	// A corrupt partition table must not wrap an offset or force a
	// multi-gigabyte allocation. Bound the largest supported flash image.
	if end > 128<<20 || entry.Offset < TableOffset+TableMaxLen {
		return fmt.Errorf("invalid flash partition %q bounds", name)
	}
	if int(end) > len(img.data) {
		extended := make([]byte, int(end))
		copy(extended, img.data)
		for i := len(img.data); i < len(extended); i++ {
			extended[i] = 0xFF
		}
		img.data = extended
	}
	dest := img.data[entry.Offset:end]
	copy(dest, data)
	for i := len(data); i < len(dest); i++ {
		dest[i] = 0xFF
	}
	return nil
}

// FindPartition scans the ESP32 partition table embedded at offset 0x8000.
func (img *Image) FindPartition(name string) (*Partition, error) {
	tableEnd := min(TableOffset+TableMaxLen, len(img.data))
	for off := TableOffset; off+EntrySize <= tableEnd; off += EntrySize {
		raw := img.data[off : off+EntrySize]
		magic := binary.LittleEndian.Uint16(raw)
		if magic == EntryMagicMD5 {
			continue
		}
		if magic != EntryMagic {
			break // 0xFFFF end-of-table or corrupt data
		}
		label := strings.TrimRight(string(raw[12:28]), "\x00")
		if label == name {
			return &Partition{
				Type:    raw[2],
				SubType: raw[3],
				Offset:  binary.LittleEndian.Uint32(raw[4:]),
				Size:    binary.LittleEndian.Uint32(raw[8:]),
				Label:   label,
			}, nil
		}
	}
	return nil, fmt.Errorf("partition %q not found in flash image", name)
}

// ConfigPayload returns the content of the wendy_conf partition of a
// Wendy Lite flash image: the magic "WYC0", the length of the protobuf
// (uint32, little endian), then the protobuf-encoded conf.
func ConfigPayload(conf *litepb.WendyConf) ([]byte, error) {
	pb, err := proto.Marshal(conf)
	if err != nil {
		return nil, err
	}
	payload := binary.LittleEndian.AppendUint32([]byte("WYC0"), uint32(len(pb)))
	return append(payload, pb...), nil
}
