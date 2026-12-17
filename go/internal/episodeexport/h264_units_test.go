package episodeexport

import (
	"bytes"
	"testing"
)

func TestH264UnitsReusesAssemblerAcrossEverySplit(t *testing.T) {
	key := annexB([]byte{7, 0x42}, []byte{8, 0x80}, []byte{0x65, 0xb8, 0xaa}, []byte{0x65, 0x4c, 0xbb})
	next := annexB([]byte{0x41, 0xc0, 0xcc})
	all := append(bytes.Clone(key), next...)
	for split := 1; split < len(all); split++ {
		var u H264Units
		var got [][]byte
		emit := func(b []byte, _ uint64) { got = append(got, bytes.Clone(b)) }
		oversized := func([]byte) { t.Fatal("unexpected oversized picture") }
		u.Push(all[:split], 0, 1024, emit, oversized)
		u.Push(all[split:], 0, 1024, emit, oversized)
		if len(got) != 1 || !bytes.Equal(got[0], key) || !bytes.Equal(u.Pending(), next) {
			t.Fatalf("split %d: emitted %x pending %x", split, got, u.Pending())
		}
	}
}

func TestH264UnitsBoundsUnfinishedPicturesAndReadMetadata(t *testing.T) {
	var u H264Units
	prefixes := 0
	emit := func([]byte, uint64) { t.Fatal("unfinished picture emitted") }
	oversized := func(prefix []byte) {
		prefixes++
		if len(prefix) != 32 || !bytes.HasPrefix(prefix, []byte{0, 0, 1, 0x65, 0xb8}) {
			t.Fatalf("unexpected oversized picture prefix: %x", prefix)
		}
	}
	u.Push([]byte{0, 0, 1, 0x65, 0xb8}, 0, 32, emit, oversized)
	for i := 0; i < 1000; i++ {
		u.Push([]byte{0xaa}, uint64(i+1), 32, emit, oversized)
		// The first timestamp and the last few bytes of a split start
		// code must suffice even when each byte has a new timestamp.
		if len(u.Pending()) > 32+H264Lookahead || len(u.assembler.chunks) > 1+H264Lookahead {
			t.Fatal("unbounded buffering")
		}
	}
	if prefixes != 1 {
		t.Fatalf("got %d oversized picture prefixes, want 1", prefixes)
	}
	key := annexB([]byte{0x65, 0xb8, 0xbb})
	next := annexB([]byte{0x41, 0xc0, 0xcc})
	var got []byte
	u.Push(append(bytes.Clone(key), next...), 0, 32, func(b []byte, _ uint64) { got = append(got, b...) }, oversized)
	if !bytes.Equal(got, key) {
		t.Fatalf("did not find the following whole picture: %x", got)
	}
}

// A three-byte start code can delimit a picture one byte over the limit
// within the six bytes of lookahead. Handle it before forwarding the next unit.
func TestH264UnitsPictureLimitAcrossSplitBoundary(t *testing.T) {
	const limit = 32
	picture := bytes.Repeat([]byte{0xaa}, limit+1)
	copy(picture, []byte{0, 0, 1, 0x65, 0xb8})
	next := []byte{0, 0, 1, 0x41, 0xc0}
	for _, size := range []int{limit, limit + 1} {
		var u H264Units
		var complete, prefix []byte
		for _, chunk := range [][]byte{picture[:size], next[:4], next[4:]} {
			u.Push(chunk, 0, limit, func(b []byte, _ uint64) { complete = bytes.Clone(b) }, func(b []byte) { prefix = bytes.Clone(b) })
		}
		if size == limit && (!bytes.Equal(complete, picture[:limit]) || prefix != nil) {
			t.Fatal("picture at the limit was not delivered intact")
		}
		if size > limit && (complete != nil || !bytes.Equal(prefix, picture[:limit])) {
			t.Fatal("oversized picture did not produce only a bounded prefix")
		}
		if !bytes.Equal(u.Pending(), next) {
			t.Fatal("lost the next picture's split start")
		}
	}
}

func TestH264UnitsResetDoesNotFlushDamagedPicture(t *testing.T) {
	var u H264Units
	u.Push([]byte{0, 0, 1, 0x65, 0xb8}, 0, 32, func([]byte, uint64) { t.Fatal("partial picture emitted") }, func([]byte) { t.Fatal("oversized picture") })
	u.Reset()
	if len(u.Pending()) != 0 {
		t.Fatal("unfinished picture retained")
	}
}

func TestH264UnitsTimestampFollowsFirstByteAcrossSplitHeaders(t *testing.T) {
	first := annexB([]byte{7, 0x42}, []byte{8, 0x80}, []byte{0x65, 0xb8, 0xaa})
	second := []byte{0, 0, 1, 0x41, 0xc0, 0xbb}
	third := annexB([]byte{0x41, 0xc0, 0xcc})
	input := bytes.Join([][]byte{first, second, third, first}, nil)
	for width := 1; width <= len(input); width++ {
		var u H264Units
		var offset int
		for i := 0; i < len(input); i += width {
			u.Push(input[i:min(i+width, len(input))], uint64(i+1), 128, func(unit []byte, stamp uint64) {
				want := uint64(offset/width*width + 1)
				if stamp != want {
					t.Fatalf("width %d, picture at %d: timestamp %d, want %d", width, offset, stamp, want)
				}
				offset += len(unit)
			}, func([]byte) { t.Fatal("unexpected oversized picture") })
		}
		if offset != len(first)+len(second)+len(third) || !bytes.Equal(u.Pending(), first) {
			t.Fatalf("width %d: emitted %d bytes, pending %x", width, offset, u.Pending())
		}
	}
}

func TestH264UnitsBeforeLossOnlyConfirmsPicturesEndingBeforeGap(t *testing.T) {
	key := annexB([]byte{0x65, 0xb8, 0xaa})
	next := annexB([]byte{0x41, 0xc0})
	for split := 0; split < len(next); split++ {
		var u H264Units
		u.Push(append(bytes.Clone(key), next[:split]...), 73, 32,
			func([]byte, uint64) { t.Fatal("sent before the boundary was known") },
			func([]byte) { t.Fatal("unexpected oversized picture") })
		var got []byte
		u.BeforeLoss(next[split:], func(unit []byte, stamp uint64) {
			if stamp != 73 {
				t.Fatalf("split %d: changed timestamp to %d", split, stamp)
			}
			got = append(got, unit...)
		})
		if !bytes.Equal(got, key) || len(u.Pending()) != 0 {
			t.Fatalf("split %d: emitted %x, pending %x", split, got, u.Pending())
		}
	}
	for _, missing := range [][]byte{
		nil, next[:5], // insufficient evidence
		{0, 0, 1, 0x65, 0x4c, 0xaa}, // continuation slice
		{0xaa, 0, 0, 1, 0x41, 0xc0}, // lost payload before boundary
	} {
		var u H264Units
		reject := func([]byte, uint64) { t.Fatalf("sent an incomplete picture on gap %x", missing) }
		u.Push(key, 1, 32, reject, func([]byte) { t.Fatal("oversized picture") })
		u.BeforeLoss(missing, reject)
		if len(u.Pending()) != 0 {
			t.Fatal("damaged suffix survived the gap")
		}
	}
}
