//go:build linux

package meshcatalog

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
)

// A client on another link that dials the host's LAN address arrives on its
// own link (Linux delivers to any local address), so admission by arrival
// link refuses it while the LAN client on the LAN link is admitted.
func TestFilteredEndpointAdmitsByArrivalLink(t *testing.T) {
	if os.Getenv("WENDY_LAN_PRIVILEGED_TEST") != "1" {
		t.Skip("requires disposable privileged Linux network namespace")
	}
	suffix := fmt.Sprint(os.Getpid() % 100000)
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %v: %s", args, err, out)
		}
	}
	peers := map[string]string{"lan": "192.168.44", "app": "10.44.4"}
	links := map[string]int{}
	for role, prefix := range peers {
		peer, hostIF, peerIF := role+suffix, "h"+role+suffix, "p"+role+suffix
		run("netns", "add", peer)
		t.Cleanup(func() { _ = exec.Command("ip", "netns", "del", peer).Run() })
		run("link", "add", hostIF, "type", "veth", "peer", "name", peerIF)
		t.Cleanup(func() { _ = exec.Command("ip", "link", "del", hostIF).Run() })
		run("link", "set", peerIF, "netns", peer)
		run("addr", "add", prefix+".1/24", "dev", hostIF)
		run("link", "set", hostIF, "up")
		run("-n", peer, "addr", "add", prefix+".2/24", "dev", peerIF)
		run("-n", peer, "link", "set", peerIF, "up")
		run("-n", peer, "link", "set", "lo", "up")
		// Like an app with internet access: everything goes through its gateway.
		run("-n", peer, "route", "add", "default", "via", prefix+".1")
		iface, err := net.InterfaceByName(hostIF)
		if err != nil {
			t.Fatal(err)
		}
		links[role] = iface.Index
	}
	_ = os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("0"), 0o644)
	lanAddress := netip.MustParseAddr("192.168.44.1")
	admit := func(local netip.Addr, ifindex int) bool {
		return local.Unmap() == lanAddress && ifindex == links["lan"]
	}
	for _, protocol := range []string{"tcp", "udp"} {
		t.Run(protocol, func(t *testing.T) {
			backend := startEcho(t, protocol)
			probe, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := probe.Addr().(*net.TCPAddr).Port
			_ = probe.Close()
			dial := func(ctx context.Context) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, protocol, backend)
			}
			target := net.JoinHostPort(lanAddress.String(), strconv.Itoa(port))
			reaches := func(role string) bool {
				peerNS, err := ns.GetNS("/run/netns/" + role + suffix)
				if err != nil {
					t.Fatal(err)
				}
				defer peerNS.Close()
				var got bool
				_ = peerNS.Do(func(ns.NetNS) error { got = echoes(t, protocol, target); return nil })
				return got
			}
			// Control: without admission the app does reach the LAN address.
			open, err := OpenEndpoint(protocol, net.JoinHostPort("::", strconv.Itoa(port)), nil, dial)
			if err != nil {
				t.Fatal(err)
			}
			if !reaches("app") {
				t.Fatal("control: the app peer cannot reach the LAN address at all")
			}
			open()
			closeEndpoint, err := OpenFilteredEndpoint(protocol, net.JoinHostPort("::", strconv.Itoa(port)), nil, dial, admit)
			if err != nil {
				t.Fatal(err)
			}
			defer closeEndpoint()
			for role, want := range map[string]bool{"lan": true, "app": false} {
				if got := reaches(role); got != want {
					t.Errorf("%s client dialing the LAN address: relayed = %v, want %v", role, got, want)
				}
			}
		})
	}
}
