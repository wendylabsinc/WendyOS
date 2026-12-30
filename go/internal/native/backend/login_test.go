package backend

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestLoginReplacementDiscardsQueuedAndLateBrowserEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBackend()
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
		b := newTestBackend()
		reader := b.EventReaderCreate()
		if err := b.login(false, func(ctx context.Context, _ bool, open func(string)) error {
			open("old")
			<-ctx.Done()
			return ctx.Err()
		}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if err := b.CancelLogin(); err != nil {
			t.Fatal(err)
		}
		ready := make(chan bool, 1)
		go func() { ready <- b.EventReaderWait(reader) }()
		synctest.Wait()
		if len(ready) != 0 {
			t.Fatal("retired browser URL signalled readiness")
		}
		b.emit(t.Context(), Event{Kind: EventLog})
		if !<-ready {
			t.Fatal("active reader retired")
		}
		if got := b.EventReaderRead(reader); len(got) != 1 || got[0].Kind != EventLog {
			t.Fatalf("unexpected events %+v", got)
		}
	})
}

func TestCommittedLoginSurvivesRetirement(t *testing.T) {
	for _, timing := range []string{"during-save-followup", "queued", "after-wait"} {
		for _, action := range []string{"cancel", "replace"} {
			t.Run(timing+"/"+action, func(t *testing.T) {
				store := filepath.Join(t.TempDir(), "account")
				synctest.Test(t, func(t *testing.T) {
					b := newTestBackend()
					reader := b.EventReaderCreate()
					if err := b.login(false, func(ctx context.Context, _ bool, _ func(string)) error {
						if err := os.WriteFile(store, []byte("saved"), 0600); err != nil {
							t.Error(err)
							return err
						}
						if timing == "during-save-followup" {
							<-ctx.Done()
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if timing == "after-wait" && !b.EventReaderWait(reader) {
						t.Fatal("missing committed login")
					}
					if action == "replace" {
						if err := b.login(true, func(ctx context.Context, _ bool, open func(string)) error {
							open("pending")
							<-ctx.Done()
							return ctx.Err()
						}); err != nil {
							t.Fatal(err)
						}
						defer b.CancelLogin()
					} else if err := b.CancelLogin(); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if !b.EventReaderWait(reader) {
						t.Fatal("missing account change")
					}
					var changes, pending int
					for _, event := range b.EventReaderRead(reader) {
						switch event.Kind {
						case EventAccountChanged:
							changes++
							if got, err := os.ReadFile(store); err != nil || string(got) != "saved" {
								t.Fatalf("account %q, error %v", got, err)
							}
						case EventLoginURL:
							if event.Text != "pending" {
								t.Fatal(event.Text)
							}
							pending++
						default:
							t.Fatalf("unexpected login event %+v", event)
						}
					}
					if changes != 1 || (pending == 1) != (action == "replace") || len(b.EventReaderRead(reader)) != 0 {
						t.Fatalf("got %d changes, %d pending URLs", changes, pending)
					}
				})
			})
		}
	}
}

func TestLoginSuccessWaitsForQueueSpaceOrShutdown(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			b := newTestBackend()
			for range cap(b.events) {
				b.emit(t.Context(), Event{Kind: EventLog})
			}
			if err := b.login(false, func(context.Context, bool, func(string)) error { return nil }); err != nil {
				t.Fatal(err)
			}
			time.Sleep(3 * time.Second)
			if shutdown {
				b.reader.shutdown()
				return
			}
			b.Poll()
			synctest.Wait()
			b.Poll()
			if got := b.Poll(); len(got) != 1 || got[0].Kind != EventLoginDone {
				t.Fatalf("lost successful login %+v", got)
			}
		})
	}
}
