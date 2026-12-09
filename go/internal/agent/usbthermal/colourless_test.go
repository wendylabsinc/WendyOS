package usbthermal

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"
)

// colourlessBefore overwrites the pairs of bytes just before the block in a
// block window with dim, colourless pixels, as the visible camera sends them
// from a dark or grey scene.
func colourlessBefore(w []byte, pairs int) {
	for i := 1; i <= pairs; i++ {
		w[windowMargin-2*i], w[windowMargin-2*i+1] = 0x3a, 0x80
	}
}

// The visible camera's bytes come before a block in the stream, and from a dim
// or colourless scene every second one of them is 0x80, exactly as in the
// thermal picture. A candidate that starts a few bytes early then has a grey
// picture too. Measured on iq8-test-1 (2026-12-08): 1064 of 7032 blocks were
// refused for this in one evening, and no frame at all came through the night
// before. The block is whole and its metadata row marks its true boundary, so
// it must be delivered.
func TestParserDeliversABlockAfterColourlessBytes(t *testing.T) {
	for _, pairs := range []int{1, 6, 73, windowMargin / 2} {
		for _, straddled := range []bool{false, true} {
			t.Run(fmt.Sprintf("pairs=%d/header=%t", pairs, straddled), func(t *testing.T) {
				w := blockWindow(t)
				colourlessBefore(w, pairs)
				if straddled {
					w = insertHeader(w, tc001Max.PictureBytes()+126*tc001Max.RowBytes())
				}
				for _, chunk := range []int{7, 1000, bulkReadBytes, len(w)} {
					p := NewParser(tc001Max)
					got := feedInChunks(p, w, chunk)
					if len(got) != 1 || !bytes.Equal(got[0], realBlock(t)) {
						t.Fatalf("chunk %d: got %d blocks, stats %+v", chunk, len(got), p.Stats())
					}
					if p.Stats().Rejected != 0 {
						t.Fatalf("chunk %d: stats %+v", chunk, p.Stats())
					}
				}
			})
		}
	}
}

// When the last temperatures have no reading they are zero, like the start of
// the metadata row, and the metadata can no longer tell the candidates apart.
// That block stays refused.
func TestParserRefusesColourlessBytesWithoutMetadataEvidence(t *testing.T) {
	w := blockWindow(t)
	colourlessBefore(w, 1)
	binary.LittleEndian.PutUint16(w[windowMargin+tc001Max.RawBytes()-2:], 0)
	p := NewParser(tc001Max)
	if got := feedInChunks(p, w, bulkReadBytes); len(got) != 0 || p.Stats().Rejected != 1 {
		t.Fatalf("got %d blocks, stats %+v", len(got), p.Stats())
	}
}

// The words before the frame counter are zero in every block seen so far, on
// exxon-01 and on iq8-test-1. The parser relies on it to settle a boundary.
func TestRealBlockMetadataStartsWithZeros(t *testing.T) {
	meta := realBlock(t)[tc001Max.MetadataOffset():]
	for i := 0; i < 2*metadataSequenceWord; i++ {
		if meta[i] != 0 {
			t.Fatalf("metadata byte %d is %#x", i, meta[i])
		}
	}
}

// A packet lost from the temperatures makes the block one row short, and
// colourless bytes before it then stand in for the missing row: the picture's
// last row lands in the temperatures and reads as 239 degC or more. The
// metadata row is where a whole block has it, so only the first temperature
// row gives the damage away.
func TestParserRefusesALostTemperaturePacketAfterColourlessBytes(t *testing.T) {
	for _, row := range []int{0, 50, 191} {
		w := blockWindow(t)
		colourlessBefore(w, windowMargin/2)
		at := windowMargin + tc001Max.PictureBytes() + row*tc001Max.RowBytes()
		damaged := append(bytes.Clone(w[:at]), w[at+usbPacketBytes:]...)
		for _, chunk := range []int{513, bulkReadBytes} {
			p := NewParser(tc001Max)
			if got := feedInChunks(p, damaged, chunk); len(got) != 0 || p.Stats().Rejected != 1 {
				t.Fatalf("row %d chunk %d: got %d blocks, stats %+v", row, chunk, len(got), p.Stats())
			}
		}
	}
}

// With colourless bytes before it, a block is delivered as it is or not at
// all. One that lost or gained a packet may come through with a wrong picture
// row, which was refused before the metadata rule; its temperatures are never
// wrong.
func FuzzParserColourlessBefore(f *testing.F) {
	f.Add(uint16(73), uint32(0), false, uint8(0), uint32(0), uint16(513))
	f.Add(uint16(2048), uint32(1), true, uint8(0), uint32(0), uint16(16384))
	f.Add(uint16(600), uint32(0), false, uint8(1), uint32(98304+512*50), uint16(1000))
	f.Add(uint16(600), uint32(0), false, uint8(2), uint32(512*50), uint16(7))
	f.Fuzz(func(t *testing.T, pairs uint16, headerAt uint32, header bool, damage uint8, damageAt uint32, chunk uint16) {
		w := blockWindow(t)
		want := bytes.Clone(w[windowMargin : windowMargin+tc001Max.BlockBytes()])
		colourlessBefore(w, int(pairs)%(windowMargin/2+1))
		damaged := damage%3 != 0
		if damaged {
			// Whole packets, anywhere in the picture or the temperatures.
			at := windowMargin + int(damageAt%uint32(tc001Max.RawBytes()/usbPacketBytes))*usbPacketBytes
			if damage%3 == 1 {
				w = append(bytes.Clone(w[:at]), w[at+usbPacketBytes:]...)
			} else {
				w = append(append(bytes.Clone(w[:at]), w[at:at+usbPacketBytes]...), w[at:]...)
			}
		} else if header {
			w = insertHeader(w, int(headerAt%uint32(tc001Max.BlockBytes()+1)))
		}
		p := NewParser(tc001Max)
		got := feedInChunks(p, w, 1+int(chunk))
		if len(got) > 1 {
			t.Fatalf("emitted %d blocks from one block", len(got))
		}
		if len(got) == 0 {
			return
		}
		if !damaged && !bytes.Equal(got[0], want) {
			t.Fatalf("silently changed a block: %+v", p.Stats())
		}
		if temps := tc001Max.PictureBytes(); !bytes.Equal(got[0][temps:], want[temps:]) {
			t.Fatalf("delivered wrong temperatures: %+v", p.Stats())
		}
	})
}
