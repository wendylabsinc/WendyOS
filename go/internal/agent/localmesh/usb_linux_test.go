//go:build linux

package localmesh

import (
	"context"
	"net"
	"testing"
	"time"
)

// The USB gadget link belongs to the Ethernet carrier. When the scan reports
// it, its listener must come up under the Ethernet link limits.
func TestLANScanStartsUSBGadgetListener(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skip("no loopback interface")
	}
	probe, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	probe.Close()

	self, _ := testCredentials(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	gadget := lanInterface{iface: *lo, ip: net.IPv6loopback, net: &net.IPNet{IP: net.IPv6loopback, Mask: net.CIDRMask(128, 128)}, cost: EthernetLinkCost, transport: "usb"}
	statuses := make(chan CarrierStatus, 16)
	done := make(chan error, 1)
	go func() {
		done <- runLANWithScan(ctx, LANConfig{
			Credentials: self, Node: &Node{Credentials: self}, Ethernet: true,
			Status: func(status CarrierStatus) {
				select {
				case statuses <- status:
				default:
				}
			},
		}, func() (lanScan, error) { return lanScan{interfaces: []lanInterface{gadget}}, nil })
	}()
	for ready := false; !ready; {
		select {
		case status := <-statuses:
			if status.Err != nil {
				t.Fatalf("USB gadget listener failed: %v", status.Err)
			}
			ready = status.Ready
		case <-ctx.Done():
			t.Fatal("USB gadget listener never became ready")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
