package backend

import (
	"testing"
	"testing/synctest"
)

func TestEventReaderKeepsUnreadEventsAcrossCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBackend()
		first := b.EventReaderCreate()
		if first == 0 || b.EventReaderCreate() != 0 {
			t.Fatal("expected exclusive ownership of the host queue")
		}
		ready := make(chan bool, 1)
		go func() { ready <- b.EventReaderWait(first) }()
		synctest.Wait()
		if len(ready) != 0 {
			t.Fatal("empty host queue did not block")
		}
		for i := range 40 {
			b.emit(t.Context(), Event{Kind: EventVideo, Stream: uint64(i)})
		}
		if !<-ready || len(b.Poll()) != 0 {
			t.Fatal("legacy poll competed with event reader")
		}
		b.EventReaderCancel(first)
		second := b.EventReaderCreate()
		b.EventReaderCancel(first)
		if second == 0 || second == first || len(b.EventReaderRead(first)) != 0 || b.EventReaderWait(first) {
			t.Fatal("old reader retained ownership")
		}
		index := 0
		for _, size := range []int{32, 8} {
			if !b.EventReaderWait(second) {
				t.Fatal("replacement missed queued events")
			}
			batch := b.EventReaderRead(second)
			if len(batch) != size {
				t.Fatalf("got %d events, want %d", len(batch), size)
			}
			for _, event := range batch {
				if event.Stream != uint64(index) {
					t.Fatalf("out of order at %d", index)
				}
				index++
			}
		}
		go func() { ready <- b.EventReaderWait(second) }()
		synctest.Wait()
		if len(ready) != 0 {
			t.Fatal("spurious wake after draining a batch")
		}
		b.EventReaderCancel(second)
		if <-ready {
			t.Fatal("cancelled wait reported readiness")
		}
		b.emit(t.Context(), Event{Kind: EventLog})
		if len(b.Poll()) != 1 {
			t.Fatal("legacy poll did not resume after cancellation")
		}
	})
}

func TestPreviewWaitIsolatedAcrossAccountChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBackend()
		reader := b.EventReaderCreate()
		global := make(chan bool, 1)
		go func() { global <- b.EventReaderWait(reader) }()
		first, second := b.PreviewCreate(), b.PreviewCreate()
		firstBatch, secondBatch := make(chan []Event, 1), make(chan []Event, 1)
		go func() { firstBatch <- b.PreviewWait(first) }()
		go func() { secondBatch <- b.PreviewWait(second) }()
		synctest.Wait()
		if len(firstBatch)+len(secondBatch) != 0 {
			t.Fatal("idle preview returned an empty batch")
		}
		b.PreviewCancel(first)
		if batch := <-firstBatch; batch == nil || len(batch) != 0 {
			t.Fatal("cancelled preview must return an empty array")
		}
		b.PreviewClose(first)
		b.preview(second).backend.emit(t.Context(), Event{Kind: EventVideo, Stream: second})
		if batch := <-secondBatch; len(batch) != 1 || batch[0].Stream != second {
			t.Fatal("wrong preview received video")
		}
		go func() { secondBatch <- b.PreviewWait(second) }()
		synctest.Wait()
		if err := b.RetirePreviews(func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		if len(<-secondBatch) != 0 || len(b.PreviewWait(second)) != 0 {
			t.Fatal("retired account retained preview events")
		}
		synctest.Wait()
		if len(global) != 0 {
			t.Fatal("preview activity interrupted host reader")
		}
		b.emit(t.Context(), Event{Kind: EventLog})
		if !<-global || len(b.EventReaderRead(reader)) != 1 {
			t.Fatal("account change retired host reader")
		}
		go func() { global <- b.EventReaderWait(reader) }()
		synctest.Wait()
		b.reader.shutdown()
		if <-global || b.EventReaderCreate() != 0 {
			t.Fatal("reader remained active after shutdown")
		}
	})
}

func TestEventReaderNextSurvivesRetiredLogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBackend()
		id := b.EventReaderCreate()
		result := make(chan []Event, 1)
		for _, cancel := range []bool{false, true} {
			attempt := b.loginAttempt.Add(1)
			b.emit(t.Context(), Event{Kind: EventLoginURL, loginAttempt: attempt})
			b.loginAttempt.Add(1)
			go func() { result <- b.EventReaderNext(id) }()
			synctest.Wait()
			if len(result) != 0 {
				t.Fatal("filtered login ended the event feed")
			}
			if cancel {
				b.EventReaderCancel(id)
				if batch := <-result; len(batch) != 0 {
					t.Fatal("cancelled reader returned events")
				}
			} else {
				b.emit(t.Context(), Event{Kind: EventVideo, Stream: 7})
				if batch := <-result; len(batch) != 1 || batch[0].Stream != 7 {
					t.Fatalf("lost subsequent video: %+v", batch)
				}
			}
		}
	})
}
