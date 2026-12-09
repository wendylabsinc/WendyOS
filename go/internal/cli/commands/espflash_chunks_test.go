package commands

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"
)

type flashBeginCmd struct{ size, blocks, blockSize, offset uint32 }

type flashDataCmd struct {
	seq   uint32
	block []byte
}

// flashROMPort is a fake ROM bootloader. It acknowledges every command and
// records the FLASH_BEGIN and FLASH_DATA commands in the order received.
type flashROMPort struct {
	scriptedReadPort
	ops    []byte
	begins []flashBeginCmd
	data   []flashDataCmd
}

func (p *flashROMPort) Write(data []byte) (int, error) {
	in := &scriptedReadPort{input: append([]byte(nil), data...)}
	frame, err := (&espFlasher{port: in}).slipDecode()
	if err != nil {
		return 0, err
	}
	op, body := frame[1], frame[8:]
	le := binary.LittleEndian.Uint32
	switch op {
	case espCmdFlashBegin:
		p.begins = append(p.begins, flashBeginCmd{le(body[0:4]), le(body[4:8]), le(body[8:12]), le(body[12:16])})
	case espCmdFlashData:
		p.data = append(p.data, flashDataCmd{seq: le(body[4:8]), block: append([]byte(nil), body[16:]...)})
	}
	p.ops = append(p.ops, op)
	// Header plus four zero status bytes: success.
	response := make([]byte, 12)
	response[0], response[1] = 1, op
	binary.LittleEndian.PutUint16(response[2:4], 4)
	p.input = append(p.input, slipEncode(response)...)
	return len(data), nil
}

func TestWriteFlashChunksSendsNoDataForErasedChunks(t *testing.T) {
	const chunk = espFlashChunkSize
	const blocks = chunk / espFlashBlockSize
	img := bytes.Repeat([]byte{0xFF}, 3*chunk+0x1234)
	for i := range chunk {
		img[i] = byte(i % 251) // chunk 0: data
	}
	// chunk 1: all 0xFF
	img[3*chunk-1] = 0 // chunk 2: 0xFF except its last byte
	// chunk 3 (0x1234 bytes, not block-aligned): all 0xFF

	p := &flashROMPort{}
	var progress []float64
	if err := (&espFlasher{port: p}).writeFlashChunks(img, func(pct float64) { progress = append(progress, pct) }); err != nil {
		t.Fatal(err)
	}

	wantBegins := []flashBeginCmd{
		{chunk, blocks, espFlashBlockSize, 0},
		{chunk, blocks, espFlashBlockSize, chunk},
		{chunk, blocks, espFlashBlockSize, 2 * chunk},
		{0x1234, 2, espFlashBlockSize, 3 * chunk},
	}
	if !reflect.DeepEqual(p.begins, wantBegins) {
		t.Fatalf("FLASH_BEGIN commands %+v, want %+v", p.begins, wantBegins)
	}

	var wantOps []byte
	wantOps = append(wantOps, espCmdFlashBegin)
	wantOps = append(wantOps, bytes.Repeat([]byte{espCmdFlashData}, blocks)...)
	wantOps = append(wantOps, espCmdFlashBegin, espCmdFlashBegin)
	wantOps = append(wantOps, bytes.Repeat([]byte{espCmdFlashData}, blocks)...)
	wantOps = append(wantOps, espCmdFlashBegin)
	if !bytes.Equal(p.ops, wantOps) {
		t.Fatalf("command order %x, want %x", p.ops, wantOps)
	}

	for i, d := range p.data {
		chunkStart := []int{0, 2 * chunk}[i/blocks]
		start := chunkStart + (i%blocks)*espFlashBlockSize
		if d.seq != uint32(i%blocks) {
			t.Errorf("FLASH_DATA %d: seq %d, want %d", i, d.seq, i%blocks)
		}
		if !bytes.Equal(d.block, img[start:start+espFlashBlockSize]) {
			t.Errorf("FLASH_DATA %d: block content differs from image at 0x%x", i, start)
		}
	}

	for i := 1; i < len(progress); i++ {
		if progress[i] < progress[i-1] {
			t.Fatalf("progress went backwards: %v", progress)
		}
	}
	if len(progress) == 0 || progress[len(progress)-1] != 1 {
		t.Fatalf("progress does not end at 1: %v", progress)
	}
}

func TestWriteFlashChunksPadsFinalBlock(t *testing.T) {
	img := bytes.Repeat([]byte{0x5A}, espFlashBlockSize+0x800)

	p := &flashROMPort{}
	if err := (&espFlasher{port: p}).writeFlashChunks(img, nil); err != nil {
		t.Fatal(err)
	}

	wantBegins := []flashBeginCmd{{uint32(len(img)), 2, espFlashBlockSize, 0}}
	if !reflect.DeepEqual(p.begins, wantBegins) {
		t.Fatalf("FLASH_BEGIN commands %+v, want %+v", p.begins, wantBegins)
	}
	if len(p.data) != 2 {
		t.Fatalf("got %d FLASH_DATA commands, want 2", len(p.data))
	}
	last := p.data[1].block
	wantLast := append(bytes.Repeat([]byte{0x5A}, 0x800), bytes.Repeat([]byte{0xFF}, espFlashBlockSize-0x800)...)
	if p.data[1].seq != 1 || !bytes.Equal(last, wantLast) {
		t.Fatalf("final block seq %d, content not data followed by 0xFF padding", p.data[1].seq)
	}
}
