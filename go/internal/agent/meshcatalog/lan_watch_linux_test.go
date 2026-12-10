//go:build linux

package meshcatalog

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

func TestLANBrowserTracksKernelAddressAndLinkChanges(t *testing.T) {
	if os.Getenv("WENDY_LAN_PRIVILEGED_TEST") != "1" {
		t.Skip("requires a disposable privileged Linux container")
	}
	if os.Getenv("WENDY_LAN_WATCH_NAMESPACE") != "1" {
		cmd := exec.Command("unshare", "--net", os.Args[0], "-test.run=^TestLANBrowserTracksKernelAddressAndLinkChanges$", "-test.v")
		cmd.Env = append(os.Environ(), "WENDY_LAN_WATCH_NAMESPACE=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	iface := fmt.Sprintf("wdyw%d", os.Getpid())
	peer := fmt.Sprintf("wdyp%d", os.Getpid())
	hostDiscoveryIP(t, "link", "add", iface, "type", "veth", "peer", "name", peer)
	t.Cleanup(func() { hostDiscoveryIP(t, "link", "del", iface) })
	hostDiscoveryIP(t, "link", "set", "dev", iface, "addrgenmode", "none")
	hostDiscoveryIP(t, "link", "set", "dev", peer, "addrgenmode", "none")
	hostDiscoveryIP(t, "link", "set", iface, "up")
	hostDiscoveryIP(t, "link", "set", peer, "up")

	browser := NewLANBrowser(true, false)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	started := make(chan struct{}, 1)
	var scans atomic.Int64
	go func() {
		done <- browser.run(ctx, func() ([]localmesh.PhysicalLANInterface, error) {
			scans.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			// Treat this veth as the LAN so the test can change it without
			// touching the network of the machine running the test.
			link, err := net.InterfaceByName(iface)
			if err != nil || link.Flags&net.FlagUp == 0 {
				return nil, err
			}
			addresses, err := link.Addrs()
			if err != nil {
				return nil, err
			}
			var result []localmesh.PhysicalLANInterface
			for _, addr := range addresses {
				if subnet, ok := addr.(*net.IPNet); ok && !subnet.IP.IsLinkLocalUnicast() {
					result = append(result, localmesh.PhysicalLANInterface{Name: iface, Index: link.Index, IP: subnet.IP, Net: subnet})
				}
			}
			return result, nil
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("browser failed to start")
	}

	awaitAddresses := func(want ...string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			browser.mu.RLock()
			var got []string
			for _, address := range browser.current {
				got = append(got, address.IP.String())
			}
			slices.Sort(got)
			browser.mu.RUnlock()
			if slices.Equal(got, want) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("interface watch did not converge to %q", want)
	}

	hostDiscoveryIP(t, "addr", "add", "192.0.2.31/24", "dev", iface)
	awaitAddresses("192.0.2.31")
	hostDiscoveryIP(t, "link", "set", iface, "down")
	awaitAddresses()
	hostDiscoveryIP(t, "link", "set", iface, "up")
	awaitAddresses("192.0.2.31")
	hostDiscoveryIP(t, "addr", "del", "192.0.2.31/24", "dev", iface)
	awaitAddresses()
	hostDiscoveryIP(t, "addr", "add", "192.0.2.42/24", "dev", iface)
	awaitAddresses("192.0.2.42")
	hostDiscoveryIP(t, "-6", "addr", "add", "fd00:4097::1/64", "dev", iface, "nodad")
	awaitAddresses("192.0.2.42", "fd00:4097::1")
	hostDiscoveryIP(t, "-6", "addr", "del", "fd00:4097::1/64", "dev", iface)
	awaitAddresses("192.0.2.42")

	// Let pending setup events settle, then cover more than the former idle scan interval.
	time.Sleep(150 * time.Millisecond)
	before := scans.Load()
	time.Sleep(5200 * time.Millisecond)
	if after := scans.Load(); after != before {
		t.Fatalf("idle interface inventory scanned again: %d -> %d", before, after)
	}
}
