package serialsession

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"
)

// A flash owns only its selected board, waits for descriptor release, and
// keeps normal commands and reconnect attempts out for the whole reservation.
func TestFlashWaitsForOwnerAndReservesOnlyItsBoard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "camera")
	other := filepath.Join(t.TempDir(), "relay")
	gate, err := Acquire(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	l, err := gate.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	gate.Close()
	requested := make(chan struct{})
	release := make(chan struct{})
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var op [1]byte
		if _, err := io.ReadFull(c, op[:]); err != nil || op[0] != Release {
			return
		}
		close(requested)
		<-release
		c.Write(op[:])
	}()
	result := make(chan *Lease, 1)
	go func() {
		ctx, l, err := ReserveFlash(t.Context(), path)
		if err != nil || Reserved(ctx) != l {
			result <- nil
			return
		}
		result <- l
	}()
	select {
	case <-requested:
	case <-time.After(2 * time.Second):
		t.Fatal("missing release request")
	}
	select {
	case <-result:
		t.Fatal("installer admitted before release")
	default:
	}
	if _, err := TryAcquire(path); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	independent, err := TryAcquire(other)
	if err != nil {
		t.Fatal(err)
	}
	independent.Close()
	close(release)
	reserved := <-result
	if reserved == nil {
		t.Fatal("no flash reservation")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := Acquire(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait behind flash: %v", err)
	}
	reserved.Close()
	again, err := TryAcquire(path)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
}
