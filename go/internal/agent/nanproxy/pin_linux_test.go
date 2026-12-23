//go:build linux

package nanproxy

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The app can swap the socket it bound for a symlink to some other datagram
// socket on the host. What the supplicant says must not be delivered there.
func TestProxyDoesNotFollowAClientSocketReplacedByASymlink(t *testing.T) {
	f := start(t)
	path := filepath.Join(f.clientDir, "app")
	app := client(t, path, f.socket)
	send(t, app, "ATTACH")
	receive(app, 2*time.Second)
	<-f.supplicant.commands
	relay := <-f.supplicant.peers

	victim := listen(t, filepath.Join(filepath.Dir(f.clientDir), "victim"))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(filepath.Dir(f.clientDir), "victim"), path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.supplicant.conn.WriteToUnix([]byte("<3>NAN-DISCOVERY-RESULT subscribe_id=8"), relay); err != nil {
		t.Fatal(err)
	}
	if got := receive(victim, 300*time.Millisecond); got != "" {
		t.Fatalf("a socket outside the client directory received %q", got)
	}
}
