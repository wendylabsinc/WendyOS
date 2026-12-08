package serialsession

import (
	"context"
	"errors"
	"io"
	"os"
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
	changed, err := gate.ProbeChange()
	if err != nil {
		t.Fatal(err)
	}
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
	if changed() {
		t.Fatal("reservation alone woke the monitor")
	}
	if err := reserved.NotifyBoardChanged(); err != nil || !changed() {
		t.Fatal("finished firmware change did not wake the parked monitor", err)
	}
	reserved.Close()
	again, err := TryAcquire(path)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
}

func TestSystemGatePublicationDuringPrivateSession(t *testing.T) {
	dir := t.TempDir()
	gate := func(name string) *os.File {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	private := &Lease{privateGate: gate("user")}
	both := &Lease{privateGate: gate("user"), sharedGate: gate("agent")}
	other := &Lease{privateGate: gate("other"), sharedGate: gate("agent")}
	try := func(l *Lease, want bool) {
		t.Helper()
		if ok, err := l.tryLock(); ok != want || err != nil {
			t.Fatalf("tryLock = %v, %v; want %v", ok, err, want)
		}
	}
	try(private, true)
	try(both, false)
	private.Close()
	try(other, true)
	try(both, false)
	// A shared-gate conflict must also release the user's gate.
	private = &Lease{privateGate: gate("user")}
	try(private, true)
	private.Close()
	other.Close()
	try(both, true)
}

func TestSelectionWithoutUSBSerialRejectsReusedPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tty")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	board := Resolve(path)
	if !board.MatchesPort(path) {
		t.Fatal("original board does not match its port")
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if board.MatchesPort(path) {
		t.Fatal("replacement board matched selected port")
	}
}
