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
		lost := func() { t.Fatal("unexpected discontinuity") }
		u.Push(all[:split], 1024, emit, lost)
		u.Push(all[split:], 1024, emit, lost)
		if len(got) != 1 || !bytes.Equal(got[0], key) || !bytes.Equal(u.Pending(), next) {
			t.Fatalf("split %d: emitted %x pending %x", split, got, u.Pending())
		}
	}
}

func TestH264UnitsBoundsUnfinishedPicturesAndReadMetadata(t *testing.T) {
	var u H264Units
	losses := 0
	emit := func([]byte) { t.Fatal("unfinished picture emitted") }
	lost := func() { losses++ }
	u.Push([]byte{0, 0, 1, 0x65, 0xb8}, 32, emit, lost)
	for i := 0; i < 1000; i++ {
		u.Push([]byte{0xaa}, 32, emit, lost)
		if len(u.Pending()) > 38 || len(u.assembler.chunks) > 1 {
			t.Fatal("unbounded buffering")
		}
	}
	if losses == 0 {
		t.Fatal("over-limit picture did not trigger recovery")
	}
	key := annexB([]byte{0x65, 0xb8, 0xbb})
	next := annexB([]byte{0x41, 0xc0, 0xcc})
	var got []byte
	u.Push(append(bytes.Clone(key), next...), 32, func(b []byte) { got = append(got, b...) }, lost)
	if !bytes.Equal(got, key) {
		t.Fatalf("did not find the following whole picture: %x", got)
	}
}

func TestH264UnitsResetDoesNotFlushDamagedPicture(t *testing.T) {
	var u H264Units
	u.Push([]byte{0, 0, 1, 0x65, 0xb8}, 32, func([]byte) { t.Fatal("partial picture emitted") }, func() { t.Fatal("loss") })
	u.Reset()
	if len(u.Pending()) != 0 {
		t.Fatal("unfinished picture retained")
	}
}
