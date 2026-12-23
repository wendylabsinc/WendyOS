package nanproxy

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

const appNDI = "wa0123456789ab"

// supplicant stands in for wpa_supplicant's control socket: it records each
// command and answers a publish with handle 7, a subscribe with handle 8 and
// anything else with "OK".
type supplicant struct {
	conn     *net.UnixConn
	commands chan string
	peers    chan *net.UnixAddr
}

type fixture struct {
	supplicant *supplicant
	socket     string // what the app sends commands to
	clientDir  string // where the app binds its reply socket
}

// shortDir is a temp dir short enough for a Unix socket path on every host.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "nanp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func listen(t *testing.T, path string) *net.UnixConn {
	t.Helper()
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func start(t *testing.T) fixture {
	t.Helper()
	dir := shortDir(t)
	s := &supplicant{conn: listen(t, filepath.Join(dir, "wpa")), commands: make(chan string, 16), peers: make(chan *net.UnixAddr, 16)}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, from, err := s.conn.ReadFromUnix(buf)
			if err != nil {
				return
			}
			command := string(buf[:n])
			if command == "ATTACH" && filepath.Base(from.Name) == "discovery" {
				_, _ = s.conn.WriteToUnix([]byte("OK\n"), from)
				continue
			}
			s.commands <- command
			s.peers <- from
			reply := "OK\n"
			switch {
			case strings.HasPrefix(command, "NAN_PUBLISH "):
				reply = "7\n"
			case strings.HasPrefix(command, "NAN_SUBSCRIBE "):
				reply = "8\n"
			}
			_, _ = s.conn.WriteToUnix([]byte(reply), from)
		}
	}()

	f := fixture{supplicant: s, socket: filepath.Join(dir, "sock", "nan0"), clientDir: filepath.Join(dir, "clients")}
	for _, d := range []string{filepath.Dir(f.socket), f.clientDir} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	proxy, err := Start(Config{
		SocketPath:  f.socket,
		ClientDir:   f.clientDir,
		UpstreamDir: filepath.Join(dir, "up"),
		Upstream:    filepath.Join(dir, "wpa"),
		NDI:         appNDI,
		Logger:      zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })
	return f
}

// client is an app's control connection: a datagram socket bound at path and
// connected to the socket the agent gave it, as wpa_ctrl does.
func client(t *testing.T, path, socket string) *net.UnixConn {
	t.Helper()
	conn, err := net.DialUnix("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"}, &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func (f fixture) client(t *testing.T) *net.UnixConn {
	return client(t, filepath.Join(f.clientDir, "app"), f.socket)
}

func send(t *testing.T, conn *net.UnixConn, command string) {
	t.Helper()
	if _, err := conn.Write([]byte(command)); err != nil {
		t.Fatalf("send %q: %v", command, err)
	}
}

// receive returns the next datagram, or "" when none arrives in time.
func receive(conn *net.UnixConn, wait time.Duration) string {
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return ""
	}
	return string(buf[:n])
}

// relayed sends a command the proxy must pass on unchanged and returns what
// the app is answered.
func relayed(t *testing.T, f fixture, app *net.UnixConn, command string) string {
	t.Helper()
	send(t, app, command)
	if got := f.supplicant.received(2 * time.Second); got != command {
		t.Fatalf("sent %q; the supplicant received %q", command, got)
	}
	<-f.supplicant.peers
	return receive(app, 2*time.Second)
}

func (s *supplicant) received(wait time.Duration) string {
	select {
	case command := <-s.commands:
		return command
	case <-time.After(wait):
		return ""
	}
}

func TestProxyRelaysASessionCommandAndItsReply(t *testing.T) {
	f := start(t)
	app := f.client(t)

	if got := relayed(t, f, app, "NAN_PUBLISH service_name=demo"); got != "7\n" {
		t.Fatalf("the app received %q; want the supplicant's reply", got)
	}
}

// The socket behind the proxy is wpa_supplicant's whole control interface for
// the interface, not a Wi-Fi Aware API: the same socket terminates the daemon,
// sets its configuration and sends vendor commands to the radio.
func TestProxyRefusesWhatIsNotASessionCommand(t *testing.T) {
	f := start(t)
	app := f.client(t)

	for name, command := range map[string]string{
		"stops the daemon":            "TERMINATE",
		"reconfigures the daemon":     "SET pkcs11_engine_path /tmp/x.so",
		"sends a vendor command":      "VENDOR 4980 1",
		"edits Wi-Fi networks":        "ADD_NETWORK",
		"stops the shared radio":      "NAN_STOP",
		"restarts the shared radio":   "NAN_START",
		"empty":                       "",
		"hides a command after a NUL": "PING\x00TERMINATE",
		"hides a command on a line":   "NAN_STATUS\nTERMINATE",
		"is only a prefix":            "NAN_PUBLISHX service_name=demo",
		"is spaced differently":       "NAN_NDP_RESPONSE  reject peer_nmi=02:00:00:00:00:01 ndp_id=1",
		"ends in a space":             "NAN_STATUS ",
		"uses a tab":                  "NAN_PEER_INFO\t02:00:00:00:00:01",
		"repeats a parameter":         "NAN_NDP_REQUEST handle=8 ndi=" + appNDI + " ndi=wnanndi0 peer_nmi=02:00:00:00:00:01",
		"cancels another's publish":   "NAN_CANCEL_PUBLISH publish_id=1",
		"cancels another's subscribe": "NAN_CANCEL_SUBSCRIBE subscribe_id=2",
		"updates another's publish":   "NAN_UPDATE_PUBLISH publish_id=1 ssi=00",
		"sends as another's service":  "NAN_TRANSMIT handle=1 req_instance_id=2 address=02:00:00:00:00:01 ssi=00",
		"rides another's discovery":   "NAN_NDP_REQUEST handle=2 ndi=" + appNDI + " peer_nmi=02:00:00:00:00:01 peer_id=2",
		"accepts in an odd case":      "NAN_NDP_RESPONSE Accept peer_nmi=02:00:00:00:00:01 ndp_id=1",
		"uses the mesh's interface":   "NAN_NDP_REQUEST handle=1 ndi=wnanndi0 peer_nmi=02:00:00:00:00:01 peer_id=2",
		"names no interface":          "NAN_NDP_REQUEST handle=1 peer_nmi=02:00:00:00:00:01 peer_id=2",
		"accepts onto no interface":   "NAN_NDP_RESPONSE accept handle=1 peer_nmi=02:00:00:00:00:01 ndp_id=1",
	} {
		send(t, app, command)
		if got := receive(app, 2*time.Second); !strings.HasPrefix(got, "FAIL") {
			t.Errorf("a command that %s was answered %q; want FAIL", name, got)
		}
	}
	if got := f.supplicant.received(200 * time.Millisecond); got != "" {
		t.Fatalf("the supplicant received %q", got)
	}
}

// A discovery handle is a small number, and wpa_supplicant lets any client
// cancel, update or send as any of them. An app may only use the ones its own
// publish and subscribe calls were given, and loses one when it cancels it.
func TestProxyLetsAnAppUseOnlyTheHandlesItCreated(t *testing.T) {
	f := start(t)
	app := f.client(t)
	relayed(t, f, app, "NAN_PUBLISH service_name=demo")   // handle 7
	relayed(t, f, app, "NAN_SUBSCRIBE service_name=demo") // handle 8

	for _, command := range []string{
		"NAN_UPDATE_PUBLISH publish_id=7 ssi=00",
		"NAN_TRANSMIT handle=8 req_instance_id=2 address=02:00:00:00:00:01 ssi=00",
		"NAN_NDP_REQUEST handle=8 ndi=" + appNDI + " peer_nmi=02:00:00:00:00:01 peer_id=2",
		"NAN_NDP_RESPONSE accept handle=7 ndi=" + appNDI + " peer_nmi=02:00:00:00:00:01 ndp_id=1 init_ndi=02:00:00:00:00:02",
		"NAN_NDP_RESPONSE reject peer_nmi=02:00:00:00:00:01 ndp_id=1 init_ndi=02:00:00:00:00:02",
		"NAN_NDP_TERMINATE peer_nmi=02:00:00:00:00:01 init_ndi=02:00:00:00:00:02 ndp_id=1",
		"NAN_CANCEL_PUBLISH publish_id=7",
	} {
		relayed(t, f, app, command)
	}

	send(t, app, "NAN_UPDATE_PUBLISH publish_id=7 ssi=00")
	if got := receive(app, 2*time.Second); !strings.HasPrefix(got, "FAIL") {
		t.Fatalf("a cancelled handle was still usable: answered %q", got)
	}
	if got := f.supplicant.received(200 * time.Millisecond); got != "" {
		t.Fatalf("the supplicant received %q", got)
	}
}

// After ATTACH the supplicant sends events whenever they happen, to the
// address the ATTACH came from.
func TestProxyDeliversEventsToTheClientThatAttached(t *testing.T) {
	f := start(t)
	app := f.client(t)
	send(t, app, "ATTACH")
	receive(app, 2*time.Second)
	<-f.supplicant.commands
	relay := <-f.supplicant.peers

	if _, err := f.supplicant.conn.WriteToUnix([]byte("<3>NAN-DISCOVERY-RESULT subscribe_id=1"), relay); err != nil {
		t.Fatal(err)
	}
	if got := receive(app, 2*time.Second); got != "<3>NAN-DISCOVERY-RESULT subscribe_id=1" {
		t.Fatalf("the app received %q; want the event", got)
	}
}

// Replies go to the path the sender bound, resolved on the host. Only a socket
// in the app's own client directory is a place the agent may send to.
func TestProxyIgnoresASenderOutsideTheClientDirectory(t *testing.T) {
	f := start(t)
	outside := client(t, filepath.Join(filepath.Dir(f.clientDir), "elsewhere"), f.socket)

	send(t, outside, "NAN_STATUS")

	if got := f.supplicant.received(200 * time.Millisecond); got != "" {
		t.Fatalf("the supplicant received %q from a sender outside the client directory", got)
	}
	if got := receive(outside, 200*time.Millisecond); got != "" {
		t.Fatalf("the proxy replied %q to a path outside the client directory", got)
	}
}

// The client never attaches. The proxy still observes the end of both
// discovery types, and can learn a fresh allocation of the same number.
func TestDiscoveryLifetimeWithoutClientAttach(t *testing.T) {
	for _, tc := range []struct{ create, id, event, use, barrier string }{
		{"NAN_PUBLISH service_name=demo ttl=1", "7", "NAN-PUBLISH-TERMINATED publish_id=7 reason=timeout", "NAN_UPDATE_PUBLISH publish_id=7 ssi=00", "NAN_SUBSCRIBE service_name=other"},
		{"NAN_SUBSCRIBE service_name=demo ttl=1", "8", "NAN-SUBSCRIBE-TERMINATED subscribe_id=8 reason=timeout", "NAN_TRANSMIT handle=8 req_instance_id=2", "NAN_PUBLISH service_name=other"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			f := start(t)
			app := f.client(t)
			send(t, app, tc.create)
			if got := f.supplicant.received(time.Second); got != tc.create {
				t.Fatalf("got %q", got)
			}
			monitor := <-f.supplicant.peers
			if got := receive(app, time.Second); got != tc.id+"\n" {
				t.Fatalf("got %q", got)
			}
			if _, err := f.supplicant.conn.WriteToUnix([]byte("<3>"+tc.event), monitor); err != nil {
				t.Fatal(err)
			}
			// A second discovery reply on the same socket follows the event.
			relayed(t, f, app, tc.barrier)
			send(t, app, tc.use)
			if got := receive(app, time.Second); got != "FAIL\n" {
				t.Fatalf("expired handle returned %q", got)
			}
			relayed(t, f, app, tc.create)
			if got := relayed(t, f, app, tc.use); got != "OK\n" {
				t.Fatalf("renewed handle returned %q", got)
			}
		})
	}
}
func TestRelayRecoversAfterUncleanShutdown(t *testing.T) {
	f := start(t)
	for _, name := range []string{"1", "discovery"} {
		path := filepath.Join(filepath.Dir(f.clientDir), "up", name)
		conn := listen(t, path)
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	app := f.client(t)
	if got := relayed(t, f, app, "PING"); got != "OK\n" {
		t.Fatalf("ping returned %q", got)
	}
	if got := relayed(t, f, app, "NAN_PUBLISH service_name=demo"); got != "7\n" {
		t.Fatalf("publish returned %q", got)
	}
}
