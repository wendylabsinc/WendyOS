package litefirmware

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestMalformedPartitionCannotGrowOrCorruptImage(t *testing.T) {
	for _, offset := range []uint32{0, TableOffset, 1 << 30, 0xfffffff0} {
		input := make([]byte, TableOffset+EntrySize)
		entry := input[TableOffset:]
		binary.LittleEndian.PutUint16(entry, EntryMagic)
		binary.LittleEndian.PutUint32(entry[4:], offset)
		binary.LittleEndian.PutUint32(entry[8:], 4096)
		copy(entry[12:], "wendy_conf")
		image := NewImage(input)
		if err := image.SetPartition("wendy_conf", []byte("test")); err == nil || !bytes.Equal(image.Bytes(), input) {
			t.Fatalf("accepted corrupt offset %#x", offset)
		}
	}
}
