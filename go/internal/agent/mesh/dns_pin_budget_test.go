package mesh

import (
	"fmt"
	"net"
	"testing"

	"github.com/miekg/dns"
	"go.uber.org/zap"
)

// gatewayWriter answers as the listener bound to one app bridge's gateway.
type gatewayWriter struct {
	captureWriter
	gateway string
}

func (g *gatewayWriter) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.ParseIP(g.gateway), Port: 53}
}

// resolveDeviceAt asks the listener on gateway for the n-th made-up device.
func resolveDeviceAt(t *testing.T, s *DNSServer, gateway string, n int) int {
	t.Helper()
	m := new(dns.Msg)
	m.SetQuestion(fmt.Sprintf("device-%08x-4000-8000-0000-%012x.mesh.wendy.internal.", n, n), dns.TypeA)
	rw := &gatewayWriter{gateway: gateway}
	s.handle(rw, m)
	if rw.msg == nil {
		t.Fatal("no reply written")
	}
	return rw.msg.Rcode
}

// A device-<uuid> name pins a VIP for any UUID, and a pin is permanent. An app
// that asks for names that do not exist must not be able to use up the pool
// every other app on the host resolves through.
func TestDNSDeviceNamesPinABoundedNumberOfNewVIPsPerBridge(t *testing.T) {
	s := NewDNSServer(zap.NewNop(), "")
	s.devicePinBudget = 3
	table, _ := newVIPTable(t)
	s.SetMeshIdentity(mustTenant(t, tenantA), table)
	const appA, appB = "10.88.0.1", "10.88.0.17"

	for n := 1; n <= 3; n++ {
		if rcode := resolveDeviceAt(t, s, appA, n); rcode != dns.RcodeSuccess {
			t.Fatalf("device %d within the budget: rcode=%d, want NOERROR", n, rcode)
		}
	}
	if rcode := resolveDeviceAt(t, s, appA, 4); rcode != dns.RcodeNameError {
		t.Fatalf("a fourth new device was pinned past a budget of 3: rcode=%d, want NXDOMAIN", rcode)
	}
	if rcode := resolveDeviceAt(t, s, appA, 2); rcode != dns.RcodeSuccess {
		t.Fatalf("an already pinned device stopped resolving: rcode=%d", rcode)
	}
	// The budget is each bridge's own, and a device anyone has pinned costs
	// nothing to resolve again.
	if rcode := resolveDeviceAt(t, s, appB, 4); rcode != dns.RcodeSuccess {
		t.Fatalf("another app's bridge was refused: rcode=%d", rcode)
	}
	if rcode := resolveDeviceAt(t, s, appA, 4); rcode != dns.RcodeSuccess {
		t.Fatalf("a device pinned through another bridge did not resolve: rcode=%d", rcode)
	}
}
