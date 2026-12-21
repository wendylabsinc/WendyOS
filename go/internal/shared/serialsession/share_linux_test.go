package serialsession

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
)

func TestSystemGatePublicationDuringPrivateSession(t *testing.T) {
	// Distinct private directories model a user flashing before the root
	// Agent's first start. The same kernel reservation spans both accounts.
	dir := t.TempDir()
	board := Board{ID: dir}
	gate := func(name string) *os.File {
		t.Helper()
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	user := &Lease{Board: board, privateGate: gate("user")}
	agent := &Lease{Board: board, privateGate: gate("root"), sharedGate: gate("system")}
	unrelated := &Lease{Board: Board{ID: dir + "-other"}, privateGate: gate("second-board")}
	lock := func(l *Lease, want bool) {
		t.Helper()
		if ok, err := l.tryLock(); ok != want || err != nil {
			t.Fatalf("tryLock = %v, %v; want %v", ok, err, want)
		}
	}
	lock(user, true)
	lock(agent, false)
	lock(unrelated, true)
	defer unrelated.Close()
	user.Close()
	lock(agent, true)
	defer agent.Close()
}

func TestIdleSystemListenerRevalidatesDeviceAccess(t *testing.T) {
	dir := t.TempDir()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	port := slave.Name()
	if err := os.Chmod(port, 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := net.Listen("unix", filepath.Join(dir, "owner.sock"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := guardEndpoint(raw, port)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	result := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		result <- err
	}()
	if err := os.Chmod(port, 0660); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrDeviceAccessChanged) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("idle listener did not retire after the tty permission grant")
	}
}

func TestExistingFileReservationBlocksNewLinuxLease(t *testing.T) {
	dir := t.TempDir()
	board := Board{ID: dir}
	open := func(name string) *os.File {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0600)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	lease := &Lease{Board: board, privateGate: open("private"), sharedGate: open("shared")}
	defer lease.Close()
	for _, name := range []string{"private", "shared"} {
		old := open(name)
		if ok, err := flock.TryLock(old); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := lease.tryLock(); ok || err != nil {
			t.Fatalf("existing %s flock failed to exclude new client: %v %v", name, ok, err)
		}
		// The failed acquisition must also give up its kernel address.
		host, ok, err := tryHostReservation(board)
		if !ok || err != nil {
			t.Fatalf("%s conflict leaked host reservation: %v %v", name, ok, err)
		}
		host.Close()
		old.Close()
	}
	if ok, err := lease.tryLock(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	for _, name := range []string{"private", "shared"} {
		old := open(name)
		if ok, err := flock.TryLock(old); ok || err != nil {
			t.Fatalf("new client failed to exclude older %s flock: %v %v", name, ok, err)
		}
		old.Close()
	}
}

func TestParkedAgentRefreshesTTYAccessWithoutReprobing(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("publishing the system gate requires root")
	}
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	dir := t.TempDir()
	gate, err := os.Create(filepath.Join(dir, "gate"))
	if err != nil {
		t.Fatal(err)
	}
	lease := &Lease{Board: Resolve(slave.Name()), sharedGate: gate}
	changed, err := lease.WatchParkedBoard()
	gate.Close() // a parked board releases all descriptors after registration
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0660, 0600, 0666} {
		if err := slave.Chmod(mode); err != nil {
			t.Fatal(err)
		}
		if changed() {
			t.Fatal("permission change alone woke physical probe")
		}
		info, err := os.Stat(gate.Name())
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("shared gate should inherit tty mode %o: %v, %v", mode, info, err)
		}
	}
}

func TestQueuedPrivateLeaseCanReachNewSystemOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("publishing a system owner requires root")
	}
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	board := Resolve(slave.Name())
	dir := t.TempDir()
	private, err := os.Create(filepath.Join(dir, "private.lock"))
	if err != nil {
		t.Fatal(err)
	}
	privateSocket := filepath.Join(dir, "private.sock")
	queued := &Lease{Board: board, privateGate: private, socket: privateSocket, privateSocket: privateSocket,
		futureSharedGate: filepath.Join(systemDir, board.gateName()+".lock")}
	defer queued.Close()
	owner, err := Acquire(t.Context(), slave.Name())
	if err != nil {
		t.Fatal(err)
	}
	listener, err := owner.Listen()
	owner.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	if ok, err := queued.tryLock(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	c, err := queued.Dial(t.Context())
	if c == nil || err != nil {
		t.Fatal("private waiter missed newly published system owner", err)
	}
	c.Close()
	if queued.sharedGate == nil {
		t.Fatal("newly published file gate was not acquired")
	}
}
