package backend

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestLoginReplacementDiscardsQueuedAndLateBrowserEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New()
		if err := b.login(false, func(ctx context.Context, _ bool, open func(string)) error {
			open("old")
			<-ctx.Done()
			open("expired")
			return errors.New("old error")
		}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		b.emit(t.Context(), Event{Kind: EventLog})
		if err := b.login(true, func(ctx context.Context, _ bool, open func(string)) error {
			open("new")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		got := b.Poll()
		if len(got) != 3 || got[0].Kind != EventLog || got[1].Text != "new" || got[2].Kind != EventLoginDone {
			t.Fatalf("unexpected events %+v", got)
		}
	})
}

func TestCancelLoginRetiresPendingCompletionForActiveReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := New()
		reader := b.EventReaderCreate()
		if err := b.login(false, func(ctx context.Context, _ bool, open func(string)) error { open("old"); return nil }); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if err := b.CancelLogin(); err != nil {
			t.Fatal(err)
		}
		if got := b.EventReaderRead(reader); len(got) != 0 {
			t.Fatalf("cancelled browser events %+v", got)
		}
	})
}
