//go:build linux

package main

import (
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/meshingress"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"go.uber.org/zap"
)

func TestHostPortExposureOwnsAndReleasesListener(t *testing.T) {
	reserve, err := net.Listen("tcp4", "127.0.0.2:0")
	if err != nil {
		t.Fatal(err)
	}
	port := reserve.Addr().(*net.TCPAddr).Port
	address := net.JoinHostPort("127.0.0.2", strconv.Itoa(port))
	_ = reserve.Close()
	manager := newMeshCatalogManager(t.TempDir(), meshingress.NewRegistry(), zap.NewNop())
	mapping := appconfig.PortMapping{Host: uint16(port), Container: 8080, Expose: []string{"host"}, BindAddress: "127.0.0.2"}
	start := func(name string) error {
		return manager.StartMeshApp(name, "com.example.host", "127.0.0.1", "lo", "/proc/self/ns/net", "127.0.0.1",
			[]appconfig.PortMapping{mapping}, appconfig.ServiceDiscoveryPolicy{})
	}
	if err := start("owner"); err != nil {
		t.Fatal(err)
	}
	defer manager.StopMeshApp("owner")
	assertListening := func(want bool) {
		t.Helper()
		conn, err := net.DialTimeout("tcp4", address, time.Second)
		if conn != nil {
			_ = conn.Close()
		}
		if (err == nil) != want {
			t.Fatalf("listener reachable = %v, want %v (err %v)", err == nil, want, err)
		}
	}
	assertListening(true)
	if err := start("conflict"); err == nil {
		t.Fatal("another app acquired an occupied host endpoint")
	}
	assertListening(true)
	manager.StopMeshApp("owner")
	assertListening(false)
	if err := start("conflict"); err != nil {
		t.Fatal(err)
	}
	defer manager.StopMeshApp("conflict")
	assertListening(true)
}

func TestHostPortBindFamiliesTCPAndUDP(t *testing.T) {
	for _, protocol := range []string{"tcp", "udp"} {
		t.Run(protocol, func(t *testing.T) {
			backend, closeBackend := testHostPortEcho(t, protocol)
			defer closeBackend()
			for _, tt := range []struct {
				bind   string
				v4, v6 bool
			}{
				{"", true, true}, {"::", true, true}, {"0:0:0:0:0:0:0:0", true, true},
				{"0.0.0.0", true, false}, {"127.0.0.1", true, false}, {"::1", false, true},
			} {
				t.Run("bind="+tt.bind, func(t *testing.T) {
					port := reserveHostPort(t, protocol)
					var manager hostPorts
					release, _, err := manager.acquire(protocol, tt.bind, port, "127.0.0.1", backend)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
					assertHostPortEcho(t, protocol, "127.0.0.1", port, tt.v4)
					assertHostPortEcho(t, protocol, "::1", port, tt.v6)
					// A wildcard UDP listener must reply from the specific
					// address the client used, even with another primary IP.
					assertHostPortEcho(t, protocol, "127.0.0.2", port, tt.v4 && tt.bind != "127.0.0.1")
					release()
					assertHostPortEcho(t, protocol, "127.0.0.1", port, false)
					assertHostPortEcho(t, protocol, "::1", port, false)
				})
			}
		})
	}
}

// reserveHostPort returns a free port below the ephemeral range, so an
// outgoing connection of the test cannot take it before the listener binds.
func reserveHostPort(t *testing.T, protocol string) uint16 {
	t.Helper()
	for range 200 {
		port := 20000 + rand.IntN(10000)
		address := net.JoinHostPort("::", strconv.Itoa(port))
		if protocol == "tcp" {
			if socket, err := net.Listen("tcp", address); err == nil {
				_ = socket.Close()
				return uint16(port)
			}
		} else if socket, err := net.ListenPacket("udp", address); err == nil {
			_ = socket.Close()
			return uint16(port)
		}
	}
	t.Fatal("no free " + protocol + " port below the ephemeral range")
	return 0
}

func testHostPortEcho(t *testing.T, protocol string) (uint16, func()) {
	t.Helper()
	const address = "127.0.0.1:0"
	if protocol == "tcp" {
		server, err := net.Listen("tcp4", address)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				conn, err := server.Accept()
				if err != nil {
					return
				}
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				var buf [64]byte
				n, _ := conn.Read(buf[:])
				_, _ = conn.Write(buf[:n])
				_ = conn.Close()
			}
		}()
		return uint16(server.Addr().(*net.TCPAddr).Port), func() { _ = server.Close() }
	}
	server, err := net.ListenPacket("udp4", address)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		var buf [64]byte
		for {
			n, peer, err := server.ReadFrom(buf[:])
			if err != nil {
				return
			}
			_, _ = server.WriteTo(buf[:n], peer)
		}
	}()
	return uint16(server.LocalAddr().(*net.UDPAddr).Port), func() { _ = server.Close() }
}

func assertHostPortEcho(t *testing.T, protocol, host string, port uint16, want bool) {
	t.Helper()
	addr := net.JoinHostPort(host, strconv.Itoa(int(port)))
	conn, err := net.DialTimeout(protocol, addr, time.Second)
	if err == nil {
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(400 * time.Millisecond))
		_, err = conn.Write([]byte("echo"))
		if err == nil {
			var buf [4]byte
			_, err = io.ReadFull(conn, buf[:])
			if err == nil && string(buf[:]) != "echo" {
				t.Fatalf("%s got %q", addr, buf)
			}
		}
	}
	if (err == nil) != want {
		t.Fatalf("%s %s replied = %v, want %v (%v)", protocol, addr, err == nil, want, err)
	}
}

// Without a bindAddress, host exposure serves only the physical LAN (and
// loopback): another app's gateway or a Wendy Net address is refused. An
// explicit wildcard keeps every address.
func TestHostExposureDefaultBindAdmitsOnlyLANDestinations(t *testing.T) {
	previous := hostLANAdmission
	hostLANAdmission = func(local netip.Addr, _ int) bool { return local.Unmap() == netip.MustParseAddr("127.0.0.1") }
	t.Cleanup(func() { hostLANAdmission = previous })
	for _, protocol := range []string{"tcp", "udp"} {
		backend, closeBackend := testHostPortEcho(t, protocol)
		for _, tt := range []struct {
			bind      string
			otherHost bool
		}{{"", false}, {"::", true}} {
			port := reserveHostPort(t, protocol)
			var manager hostPorts
			release, _, err := manager.acquire(protocol, tt.bind, port, "127.0.0.1", backend)
			if err != nil {
				t.Fatal(err)
			}
			assertHostPortEcho(t, protocol, "127.0.0.1", port, true)
			assertHostPortEcho(t, protocol, "127.0.0.2", port, tt.otherHost)
			release()
		}
		closeBackend()
	}
}

// Host-exposed ports are checked before a deploy replaces the running
// version: another app's listener or a foreign process refuses the deploy,
// while the app's own listener lets a redeploy through.
func TestCheckHostPortsBeforeReplace(t *testing.T) {
	manager := newMeshCatalogManager(t.TempDir(), meshingress.NewRegistry(), zap.NewNop())
	backend, closeBackend := testHostPortEcho(t, "tcp")
	defer closeBackend()
	held := reserveHostPort(t, "tcp")
	exposed := func(port uint16) []appconfig.PortMapping {
		return []appconfig.PortMapping{{Host: port, Container: backend, Expose: []string{"host"}, BindAddress: "127.0.0.1"}}
	}
	if err := manager.StartMeshApp("owner", "com.example.owner", "127.0.0.1", "lo", "/proc/self/ns/net", "127.0.0.1",
		exposed(held), appconfig.ServiceDiscoveryPolicy{}); err != nil {
		t.Fatal(err)
	}
	defer manager.StopMeshApp("owner")
	if err := manager.CheckHostPorts("com.example.owner", exposed(held)); err != nil {
		t.Fatalf("redeploy over the app's own listener refused: %v", err)
	}
	err := manager.CheckHostPorts("com.example.other", exposed(held))
	if err == nil || !strings.Contains(err.Error(), "com.example.owner") {
		t.Fatalf("port held by another app: got %v, want an error naming com.example.owner", err)
	}
	foreign, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer foreign.Close()
	busy := uint16(foreign.Addr().(*net.TCPAddr).Port)
	if err := manager.CheckHostPorts("com.example.other", exposed(busy)); err == nil {
		t.Fatal("port held by another process passed the check")
	}
	free := reserveHostPort(t, "tcp")
	if err := manager.CheckHostPorts("com.example.other", exposed(free)); err != nil {
		t.Fatalf("free port refused: %v", err)
	}
	peerOnly := []appconfig.PortMapping{{Host: busy, Container: backend}}
	if err := manager.CheckHostPorts("com.example.other", peerOnly); err != nil {
		t.Fatalf("a port not exposed on the host was checked: %v", err)
	}
}
