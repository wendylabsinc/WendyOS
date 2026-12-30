//go:build darwin && !ios

package diskaccess

import (
	"golang.org/x/sys/unix"
	"os"
	"testing"
)

func TestReceiveDescriptor(t *testing.T) {
	for _, name := range []string{"/dev/rdisk0", "/dev/disk9", "/dev/rdisk12s1", "/tmp/rdisk3", "/dev/rdisk2/../rdisk3"} {
		if wholeDisk.MatchString(name) {
			t.Fatalf("unsafe path %s", name)
		}
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pair[0])
	defer unix.Close(pair[1])
	f, err := os.CreateTemp(t.TempDir(), "descriptor")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for count := 0; count < 3; count++ {
		fds := []int{int(f.Fd()), int(f.Fd())}
		var rights []byte
		if count > 0 {
			rights = unix.UnixRights(fds[:count]...)
		}
		if err := unix.Sendmsg(pair[0], []byte{'x'}, rights, nil, 0); err != nil {
			t.Fatal(err)
		}
		received, err := receive(pair[1], "test")
		if count != 1 {
			if err == nil {
				received.Close()
				t.Fatal("accepted wrong descriptor count")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		a, err := received.Stat()
		received.Close()
		b, _ := f.Stat()
		if err != nil || !os.SameFile(a, b) {
			t.Fatal("descriptor mismatch", err)
		}
	}
}
