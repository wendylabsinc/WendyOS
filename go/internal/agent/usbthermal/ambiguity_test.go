package usbthermal

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"
)

// A hot temperature word may have the same high byte as a picture's neutral
// chroma. Extending the end marker then admits a shifted picture and replaces
// the last temperatures with metadata zeros, which CheckTemperatures permits.
// Reject that ambiguity rather than making the scene temperature a boundary.
func TestParserRejectsAmbiguousHotEndRun(t *testing.T) {
	for _, count := range []uint16{0x8000, celsiusToCounts(240), 0x80ff} {
		for _, extraPairs := range []int{1, 6, 32, 73} {
			for _, straddled := range []bool{false, true} {
				t.Run(fmt.Sprintf("count=%x/pairs=%d/header=%t", count, extraPairs, straddled), func(t *testing.T) {
					w := blockWindow(t)
					for off := windowMargin + tc001Max.PictureBytes(); off < windowMargin+tc001Max.RawBytes(); off += 2 {
						binary.LittleEndian.PutUint16(w[off:], count)
					}
					extendEndRun(w, extraPairs)
					if straddled {
						w = insertHeader(w, tc001Max.PictureBytes()+126*tc001Max.RowBytes())
					}
					for _, chunk := range []int{7, 1000, bulkReadBytes, len(w)} {
						p := NewParser(tc001Max)
						if got := feedInChunks(p, w, chunk); len(got) != 0 {
							t.Fatalf("chunk %d: emitted %d ambiguous blocks", chunk, len(got))
						}
						if p.Stats().Rejected != 1 {
							t.Fatalf("chunk %d: stats %+v", chunk, p.Stats())
						}
						// Rejecting one run must not poison the next intact block.
						got := feedInChunks(p, blockWindow(t), chunk)
						if len(got) != 1 || !bytes.Equal(got[0], realBlock(t)) {
							t.Fatalf("chunk %d: failed to resynchronize: %d blocks, stats %+v", chunk, len(got), p.Stats())
						}
					}
				})
			}
		}
	}
}

// A small hot region is enough to create the ambiguity: most of the scene
// can remain at room temperature. Temperature-distribution heuristics cannot
// replace structural framing.
func TestParserRejectsAmbiguousMixedScene(t *testing.T) {
	w := blockWindow(t)
	for i := 0; i < 32; i++ {
		binary.LittleEndian.PutUint16(w[windowMargin+tc001Max.PictureBytes()+2*i:], celsiusToCounts(240))
	}
	extendEndRun(w, 32)
	p := NewParser(tc001Max)
	if got := feedInChunks(p, w, bulkReadBytes); len(got) != 0 || p.Stats().Rejected != 1 {
		t.Fatalf("got %d blocks, stats %+v", len(got), p.Stats())
	}
}

func TestParserRejectsHotPacketDamage(t *testing.T) {
	w := blockWindow(t)
	for off := windowMargin + tc001Max.PictureBytes(); off < windowMargin+tc001Max.RawBytes(); off += 2 {
		binary.LittleEndian.PutUint16(w[off:], celsiusToCounts(240))
	}
	at := windowMargin + tc001Max.PictureBytes() + 50*tc001Max.RowBytes()
	for _, duplicate := range []bool{false, true} {
		damaged := bytes.Clone(w[:at])
		if duplicate {
			damaged = append(damaged, w[at:at+usbPacketBytes]...)
			damaged = append(damaged, w[at:]...)
		} else {
			damaged = append(damaged, w[at+usbPacketBytes:]...)
		}
		p := NewParser(tc001Max)
		if got := feedInChunks(p, damaged, 513); len(got) != 0 || p.Stats().Rejected != 1 {
			t.Fatalf("duplicate=%t: got %d blocks, stats %+v", duplicate, len(got), p.Stats())
		}
	}
}

func extendEndRun(w []byte, pairs int) {
	after := windowMargin + tc001Max.BlockBytes()
	for i := 0; i < 2*pairs; i += 2 {
		w[after+i], w[after+i+1] = 0xff, 0
	}
	// End the run explicitly, independently of the following captured pixel.
	w[after+2*pairs] = 0
}

// A header immediately before the picture can be interpreted as either a
// prefix or a spliced first header. These describe the SAME block and must not
// make the parser reject it. Joining exactly at that header has no earlier
// history in which to search for shorter candidates.
func TestParserUniqueBlockAtStartOfStream(t *testing.T) {
	for _, prefixHeader := range []bool{false, true} {
		block := realBlock(t)
		w := append(bytes.Clone(block), 0, 0)
		if prefixHeader {
			w = append(bytes.Clone(straddleHeader), w...)
		}
		p := NewParser(tc001Max)
		got := feedInChunks(p, w, 513)
		if len(got) != 1 || !bytes.Equal(got[0], block) || p.Stats().Rejected != 0 {
			t.Fatalf("header=%t: got %d blocks, stats %+v", prefixHeader, len(got), p.Stats())
		}
	}
}

// Keep the bytes of a known complete block intact while varying the exact
// conditions that can confuse framing. A frame may be conservatively rejected
// (e.g. a header splits the end row), but it must never be silently shifted.
func FuzzParserHotEndRun(f *testing.F) {
	f.Add(uint16(0x8049), uint16(32), uint32(0), uint16(1000), false)
	f.Add(uint16(0x8000), uint16(1), uint32(162816), uint16(513), true)
	f.Add(uint16(52700), uint16(0), uint32(0), uint16(16384), true)
	f.Fuzz(func(t *testing.T, count, extra uint16, headerAt uint32, chunk uint16, header bool) {
		w := blockWindow(t)
		// Every word remains a permitted measured value, including the 0x80xx band.
		if count < floorCounts {
			count = floorCounts
		}
		if count == 0xffff {
			count--
		}
		for off := windowMargin + tc001Max.PictureBytes(); off < windowMargin+tc001Max.RawBytes(); off += 2 {
			binary.LittleEndian.PutUint16(w[off:], count)
		}
		want := bytes.Clone(w[windowMargin : windowMargin+tc001Max.BlockBytes()])
		extendEndRun(w, int(extra%257))
		if header {
			w = insertHeader(w, int(headerAt%uint32(tc001Max.BlockBytes()+1)))
		}
		p := NewParser(tc001Max)
		got := feedInChunks(p, w, 1+int(chunk))
		if len(got) > 1 {
			t.Fatalf("emitted %d blocks from one block", len(got))
		}
		if len(got) == 1 && !bytes.Equal(got[0], want) {
			t.Fatalf("silently changed a block: %+v", p.Stats())
		}
		if len(p.buf) > compactThreshold+tc001Max.BlockBytes() {
			t.Fatalf("parser retained %d bytes", len(p.buf))
		}
	})
}

// Invalid pixel markers are legitimate plane data. Alongside hot words they
// can resemble a composite header, even though no header was inserted. The
// parser may conservatively reject such a block, but must not strip its pixels.
func TestParserHeaderLookingTemperatures(t *testing.T) {
	for _, off := range []int{tc001Max.PictureBytes(), tc001Max.PictureBytes() + 126*tc001Max.RowBytes(), tc001Max.RawBytes() - headerLength} {
		for _, inserted := range []bool{false, true} {
			w := blockWindow(t)
			counts := []uint16{0x8c0c, 19000, 19001, 19002, 19003, 0}
			for i, count := range counts {
				binary.LittleEndian.PutUint16(w[windowMargin+off+2*i:], count)
			}
			want := bytes.Clone(w[windowMargin : windowMargin+tc001Max.BlockBytes()])
			if _, ok := ParseHeader(want[off:]); !ok {
				t.Fatal("fixture does not resemble a header")
			}
			if err := rawFrameOf(want[:tc001Max.RawBytes()]).CheckTemperatures(); err != nil {
				t.Fatalf("fixture is not permitted temperature data: %v", err)
			}
			if inserted {
				w = insertHeader(w, tc001Max.PictureBytes()+tc001Max.RowBytes())
			}
			for _, chunk := range []int{7, 513, bulkReadBytes, len(w)} {
				p := NewParser(tc001Max)
				got := feedInChunks(p, w, chunk)
				if len(got) > 1 || (len(got) == 1 && !bytes.Equal(got[0], want)) {
					t.Fatalf("off=%d inserted=%t chunk=%d: altered temperature data", off, inserted, chunk)
				}
				if len(got) == 0 && p.Stats().Rejected != 1 {
					t.Fatalf("off=%d: rejection not recorded: %+v", off, p.Stats())
				}
			}
		}
	}
}
