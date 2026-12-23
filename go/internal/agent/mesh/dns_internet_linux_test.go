//go:build linux

package mesh

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/miekg/dns"
	"go.uber.org/zap"
)

// Run inside a disposable privileged Linux namespace with iproute2 and iptables.
func TestVirtualInternetDNSNamespaces(t *testing.T) {
	if os.Getenv("WENDY_TEST_VIRTUAL_NETWORK") != "1" {
		t.Skip("requires privileged network namespaces")
	}
	ip := func(args ...string) {
		t.Helper()
		out, err := exec.Command("ip", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ip %v: %v: %s", args, err, out)
		}
	}
	suffix := strconv.Itoa(os.Getpid())
	bridge := "wdns" + suffix
	const gateway = "10.202.42.1"
	ip("link", "add", bridge, "type", "bridge")
	t.Cleanup(func() { ip("link", "del", bridge) })
	ip("addr", "add", gateway+"/28", "dev", bridge)
	ip("link", "set", bridge, "up")
	namespaces := []string{"on" + suffix, "off" + suffix}
	for i, name := range namespaces {
		peer := "v" + name
		ip("netns", "add", name)
		t.Cleanup(func() { ip("netns", "del", name) })
		ip("link", "add", peer, "type", "veth", "peer", "name", "eth0", "netns", name)
		ip("link", "set", peer, "master", bridge)
		ip("link", "set", peer, "up")
		ip("-n", name, "addr", "add", fmt.Sprintf("10.202.42.%d/28", i+2), "dev", "eth0")
		ip("-n", name, "link", "set", "eth0", "up")
		ip("-n", name, "link", "set", "lo", "up")
	}
	upstream, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	ready := make(chan struct{})
	fake := &dns.Server{PacketConn: upstream, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		calls.Add(1)
		_ = w.WriteMsg(new(dns.Msg).SetReply(r))
	})}
	go fake.ActivateAndServe()
	<-ready
	t.Cleanup(func() { _ = fake.Shutdown() })
	s := NewDNSServer(zap.NewNop(), upstream.LocalAddr().String())
	table, _ := newVIPTable(t)
	s.SetMeshIdentity(mustTenant(t, tenantA), table)
	if err := s.EnsureListener(gateway); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.ReleaseListener(gateway) })
	check := func(name, host string, want int) {
		t.Helper()
		err := ns.WithNetNSPath("/run/netns/"+name, func(_ ns.NetNS) error {
			msg := new(dns.Msg)
			msg.SetQuestion(host, dns.TypeA)
			resp, _, err := (&dns.Client{Timeout: time.Second}).Exchange(msg, gateway+":53")
			if err != nil {
				return err
			}
			if resp.Rcode != want {
				return fmt.Errorf("rcode %d, want %d", resp.Rcode, want)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%s query %s: %v", name, host, err)
		}
	}
	for range 2 {
		closeDNS, err := s.StartInternetDNS("/run/netns/"+namespaces[0], gateway)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range namespaces {
			check(name, "device-"+deviceUUID+".mesh.wendy.internal.", dns.RcodeSuccess)
		}
		before := calls.Load()
		check(namespaces[1], "example.org.", dns.RcodeRefused)
		if calls.Load() != before {
			t.Fatal("denied sibling reached upstream")
		}
		check(namespaces[0], "example.org.", dns.RcodeSuccess)
		if calls.Load() != before+1 {
			t.Fatal("enabled service did not reach upstream")
		}
		closeDNS()
		check(namespaces[0], "example.org.", dns.RcodeRefused)
		if calls.Load() != before+1 {
			t.Fatal("revoked namespace reached upstream")
		}
	}
}
