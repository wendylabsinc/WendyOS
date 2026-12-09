package serialsession

import (
	"context"
	"errors"
	"fmt"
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
func TestFlashReservationGivesUpBehindAForegroundCommand(t *testing.T) {
	previous := FlashReserveWait
	t.Cleanup(func() { FlashReserveWait = previous })
	FlashReserveWait = 200 * time.Millisecond
	path := filepath.Join(t.TempDir(), "camera")
	holder, err := Acquire(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, l, err := ReserveFlash(t.Context(), Resolve(path)); !errors.Is(err, ErrBusy) || l != nil {
		t.Fatalf("reservation behind a held board returned %v", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("reservation waited %v", waited)
	}
	FlashReserveWait = 5 * time.Second
	time.AfterFunc(100*time.Millisecond, func() { holder.Close() })
	_, l, err := ReserveFlash(t.Context(), Resolve(path))
	if err != nil {
		t.Fatalf("reservation after release returned %v", err)
	}
	l.Close()
}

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
	if err := os.MkdirAll(private, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := unixSocketDirectory(private, name)
	if err != nil {
		t.Fatal(err)
	}
	short, err := unixSocketDirectory("/short", name)
	if err != nil || dir == private || short != "/short" {
		t.Fatal("unexpected socket directory selection", dir)
	}
	again, err := unixSocketDirectory(private, name)
	if err != nil || again != dir {
		t.Fatalf("next process picked %q, %v; want %q", again, err, dir)
	}
	if filepath.Base(dir) != fmt.Sprintf("wendy-lite-usb-%d", os.Geteuid()) {
		t.Cleanup(func() { os.Remove(dir) })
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

func TestLongHomeSharesPrivateDirectoryWhenLegacyNameIsUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "ios" {
		t.Skip("filesystem Unix sockets only")
	}
	private, parent := t.TempDir(), t.TempDir()
	legacy := filepath.Join(parent, "legacy")
	if err := os.WriteFile(legacy, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// First-use callers from independent invocations must agree on one directory.
	type result struct {
		path string
		err  error
	}
	results := make(chan result, 8)
	for range cap(results) {
		go func() { path, err := shortSocketDirectory(private, parent, legacy); results <- result{path, err} }()
	}
	var first string
	for range cap(results) {
		got := <-results
		if got.err != nil || got.path == legacy || filepath.Dir(got.path) != parent || !privateSocketDirectoryExists(got.path) {
			t.Fatalf("unexpected socket directory %q: %v", got.path, got.err)
		}
		if first != "" && first != got.path {
			t.Fatalf("concurrent callers picked %q and %q", first, got.path)
		}
		first = got.path
	}
	// A temporary-directory cleanup must not strand the private record.
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	again, err := shortSocketDirectory(private, parent, legacy)
	if err != nil || again == first || again == legacy || !privateSocketDirectoryExists(again) {
		t.Fatalf("recovered directory %q, error %v", again, err)
	}
}

func TestSeriallessCOMSelectionRequiresOriginalArrival(t *testing.T) {
	selected := portInstance{com: true, deviceID: "USB-PNP-A", arrival: 100}
	if !selected.matches(selected) {
		t.Fatal("original COM attachment did not match")
	}
	for _, current := range []portInstance{
		{com: true, deviceID: "USB-PNP-B", arrival: 100},
		{com: true, deviceID: "USB-PNP-A", arrival: 101},
		{com: true, deviceID: "USB-PNP-A"},
		{com: true},
	} {
		if selected.matches(current) {
			t.Fatalf("selected board matched unrelated or unverifiable arrival: %+v", current)
		}
	}
	unknown := portInstance{com: true}
	if unknown.matches(unknown) {
		t.Fatal("two missing COM observations cannot establish board continuity")
	}
}
