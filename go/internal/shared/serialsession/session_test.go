package serialsession

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
		ctx, l, err := ReserveFlash(t.Context(), Resolve(path))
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

func TestFlashRejectsReplacementAfterSelection(t *testing.T) {
	port := filepath.Join(t.TempDir(), "tty")
	if err := os.WriteFile(port, nil, 0600); err != nil {
		t.Fatal(err)
	}
	board := Resolve(port)
	if err := os.Rename(port, port+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(port, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, lease, err := ReserveFlash(t.Context(), board); err == nil {
		lease.Close()
		t.Fatal("admitted replacement board after selection")
	}
}

// Keep filesystem socket paths valid even for home directories supplied by a
// network directory service. The fallback must be predictable across processes.
func TestLongUnixHomeCanPublishManagementSocket(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "ios" {
		t.Skip("filesystem Unix sockets only")
	}
	private := filepath.Join(t.TempDir(), strings.Repeat("h", 80), ".wendy-usb")
	name := strings.Repeat("a", 24)
	dir := unixSocketDirectory(private, name, os.Geteuid())
	if dir == private || unixSocketDirectory("/short", name, os.Geteuid()) != "/short" {
		t.Fatal("unexpected socket directory selection", dir)
	}
	if err := ensurePrivateDirectory(dir); err != nil {
		t.Fatal(err)
	}
	// Generate a distinct board name so concurrent test runs cannot collide.
	board := Resolve(private)
	lease, err := locate(board.Port)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	lease.socket = filepath.Join(dir, filepath.Base(lease.socket))
	lease.privateSocket = lease.socket
	l, err := lease.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := lease.Dial(t.Context())
	if err != nil || c == nil {
		t.Fatalf("dial long-home fallback: %v", err)
	}
	c.Close()
}

func TestPrivateObservationSeesChangePublishedBySystemAgent(t *testing.T) {
	dir := t.TempDir()
	private, err := os.Create(filepath.Join(dir, "private.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer private.Close()
	path := filepath.Join(dir, "system.lock")
	lease := &Lease{privateGate: private, futureSharedGate: path}
	changed, err := lease.ProbeChange()
	if err != nil {
		t.Fatal(err)
	}
	system, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer system.Close()
	if changed() {
		t.Fatal("first publication retried an unchanged board")
	}
	if _, err := system.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if !changed() {
		t.Fatal("missed board update after first publication")
	}
}
