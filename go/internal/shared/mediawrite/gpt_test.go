package mediawrite

import (
	"encoding/binary"
	"testing"
)

func TestResizeProtectiveMBR(t *testing.T) {
	newMBR := func(size uint32) *memReadWriterAt {
		m := &memReadWriterAt{buf: make([]byte, 512)}
		e := m.buf[446:462]
		e[4] = 0xEE
		binary.LittleEndian.PutUint32(e[8:12], 1)
		binary.LittleEndian.PutUint32(e[12:16], size)
		m.buf[510], m.buf[511] = 0x55, 0xAA
		return m
	}
	size := func(m *memReadWriterAt) uint32 { return binary.LittleEndian.Uint32(m.buf[446+12:]) }

	m := newMBR(490733567) // the 251 GB disk the Jetson image declares
	if err := resizeProtectiveMBR(m, 512, 490733568, 250069680); err != nil || size(m) != 250069679 {
		t.Fatalf("shrunk protective MBR = %d, %v; want 250069679", size(m), err)
	}
	// Past 2 TiB the field saturates instead of wrapping.
	m = newMBR(490733567)
	if err := resizeProtectiveMBR(m, 512, 490733568, 7814037168); err != nil || size(m) != 0xFFFFFFFF {
		t.Fatalf("protective MBR for a 4 TB drive = %#x, %v; want 0xffffffff", size(m), err)
	}
	// An entry that did not cover the declared disk (a hybrid MBR) stays.
	m = newMBR(2048)
	if err := resizeProtectiveMBR(m, 512, 490733568, 250069680); err != nil || size(m) != 2048 {
		t.Fatalf("hybrid MBR entry = %d, %v; want it left at 2048", size(m), err)
	}
}

type memReadWriterAt struct{ buf []byte }

func (m *memReadWriterAt) ReadAt(p []byte, off int64) (int, error) {
	return copy(p, m.buf[off:]), nil
}

func (m *memReadWriterAt) WriteAt(p []byte, off int64) (int, error) {
	return copy(m.buf[off:], p), nil
}
