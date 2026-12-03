//go:build linux || (darwin && !ios)

package liteclient

import (
	"bytes"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestUSBTTYDeadlineAndReopen(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	path := slave.Name()
	defer slave.Close()

	raw, err := openUSBTTY(path)
	if err != nil {
		t.Fatal(err)
	}
	port := raw.(*usbTTY)
	defer port.Close()
	if err := port.SetReadTimeout(25 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	var got [3]byte
	if n, err := port.Read(got[:]); n != 0 || err != nil {
		t.Fatalf("idle read n=%d err=%v", n, err)
	}
	want := []byte{0, '\r', 0xff}
	if _, err := master.Write(want); err != nil {
		t.Fatal(err)
	}
	if n, err := port.Read(got[:]); n != len(want) || err != nil || !bytes.Equal(got[:], want) {
		t.Fatalf("raw read %x, n=%d err=%v", got, n, err)
	}
	if err := port.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openUSBTTY(path)
	if err != nil {
		t.Fatalf("reopen after exclusive ownership: %v", err)
	}
	reopened.Close()
}
