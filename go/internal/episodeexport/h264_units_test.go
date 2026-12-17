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
		emit := func(b []byte) { got = append(got, bytes.Clone(b)) }
		oversized := func([]byte) { t.Fatal("unexpected oversized picture") }
		u.Push(all[:split], 1024, emit, oversized)
		u.Push(all[split:], 1024, emit, oversized)
		if len(got) != 1 || !bytes.Equal(got[0], key) || !bytes.Equal(u.Pending(), next) {
			t.Fatalf("split %d: emitted %x pending %x", split, got, u.Pending())
		}
	}
}

func TestH264UnitsBoundsUnfinishedPicturesAndReadMetadata(t *testing.T) {
	var u H264Units
	prefixes := 0
	emit := func([]byte) { t.Fatal("unfinished picture emitted") }
	oversized := func(prefix []byte) {
		prefixes++
		if len(prefix) != 32 || !bytes.HasPrefix(prefix, []byte{0, 0, 1, 0x65, 0xb8}) {
			t.Fatalf("unexpected oversized picture prefix: %x", prefix)
		}
	}
	u.Push([]byte{0, 0, 1, 0x65, 0xb8}, 32, emit, oversized)
	for i := 0; i < 1000; i++ {
		u.Push([]byte{0xaa}, 32, emit, oversized)
		if len(u.Pending()) > 38 || len(u.assembler.chunks) > 1 {
			t.Fatal("unbounded buffering")
		}
	}
	if prefixes != 1 {
		t.Fatalf("got %d oversized picture prefixes, want 1", prefixes)
	}
	key := annexB([]byte{0x65, 0xb8, 0xbb})
	next := annexB([]byte{0x41, 0xc0, 0xcc})
	var got []byte
	u.Push(append(bytes.Clone(key), next...), 32, func(b []byte) { got = append(got, b...) }, oversized)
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
			u.Push(chunk, limit, func(b []byte) { complete = bytes.Clone(b) }, func(b []byte) { prefix = bytes.Clone(b) })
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
	u.Push([]byte{0, 0, 1, 0x65, 0xb8}, 32, func([]byte) { t.Fatal("partial picture emitted") }, func([]byte) { t.Fatal("oversized picture") })
	u.Reset()
	if len(u.Pending()) != 0 {
		t.Fatal("unfinished picture retained")
	}
}
