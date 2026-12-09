package rtps

import (
	"bytes"
	"testing"
)

// A sample too large for one datagram leaves as DATA_FRAG submessages, one a
// datagram, that this package's own reader puts back together.
func TestWriteSendsALargeSampleInFragments(t *testing.T) {
	_, w, _, user := matchedWriter(t)
	// A 256x192 grid of 16-bit values in a sensor_msgs/msg/Image, give or take
	// its header, and not a multiple of four bytes.
	payload := make([]byte, 98_401)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	payload[0], payload[1], payload[2], payload[3] = 0x00, 0x01, 0x00, 0x00
	sent := bytes.Clone(payload)
	if err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payload, sent) {
		t.Fatal("Write changed the caller's payload")
	}

	reader := newParticipant(Config{DomainID: 200})
	writer := w.GUID()
	var whole []byte
	var fragments, heartbeats int
	subs := readSubmessages(t, user)
	for i, r := range subs {
		switch r.sub.Kind {
		case subINFO_TS:
		case subDATAFRAG:
			if r.sub.Flags&0x0e != 0 {
				t.Fatalf("fragment flags %#x: no inline QoS and no key are sent", r.sub.Flags)
			}
			f, err := ParseDataFrag(r.sub)
			if err != nil {
				t.Fatal(err)
			}
			fragments++
			if f.WriterID != writer.EntityID || f.ReaderID != entityUnknown || f.WriterSN != 1 {
				t.Fatalf("fragment from %#x to %#x of sample %d", f.WriterID, f.ReaderID, f.WriterSN)
			}
			if int(f.FragmentStartingNum) != fragments || f.FragmentsInSubmessage != 1 || f.FragmentSize != fragmentBytes || f.SampleSize != 98_404 {
				t.Fatalf("fragment %d = number %d, %d in the submessage, size %d, sample of %d bytes",
					fragments, f.FragmentStartingNum, f.FragmentsInSubmessage, f.FragmentSize, f.SampleSize)
			}
			if len(f.Payload) > fragmentBytes || len(f.Payload)%4 != 0 {
				t.Fatalf("fragment %d carries %d bytes", fragments, len(f.Payload))
			}
			if got, complete := reader.addUserDataFrag(writer, f); complete {
				whole = got
			}
		case subHEARTBEAT:
			heartbeats++
			hb, err := ParseHeartbeat(r.sub)
			if err != nil {
				t.Fatal(err)
			}
			if i != len(subs)-1 || hb.FirstSN != 2 || hb.LastSN != 1 {
				t.Fatalf("heartbeat %+v at submessage %d of %d: want one after the last fragment saying sample 1 cannot be resent", hb, i+1, len(subs))
			}
		default:
			t.Fatalf("unexpected submessage %#x", r.sub.Kind)
		}
	}
	if want := (98_404 + fragmentBytes - 1) / fragmentBytes; fragments != want || heartbeats != 1 {
		t.Fatalf("%d fragments and %d heartbeats, want %d and 1", fragments, heartbeats, want)
	}
	// Padded to four bytes, with the padding recorded where DATA records it.
	want := append(bytes.Clone(sent), 0, 0, 0)
	want[3] = 0x03
	if !bytes.Equal(whole, want) {
		t.Fatalf("the reader put together %d bytes, not the %d that were written", len(whole), len(want))
	}

	if err := w.Write([]byte{0x00, 0x01, 0x00, 0x00, 9}); err != nil {
		t.Fatal(err)
	}
	if got := ofKind(readSubmessages(t, user), subDATA, writer.EntityID); len(got) != 1 || got[0].data.WriterSN != 2 {
		t.Fatalf("a small sample after a fragmented one: %d DATA submessages", len(got))
	}
}

func TestWriteKeepsASampleThatFitsOneDatagramWhole(t *testing.T) {
	if maxDatagramPayload != 60*1024 {
		t.Fatalf("a sample is sent whole up to %d bytes; readers of the existing topics have always been sent 60 KiB whole", maxDatagramPayload)
	}
}
