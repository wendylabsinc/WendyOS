//go:build linux

package meshcatalog

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/miekg/dns"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"golang.org/x/net/ipv4"
)

func TestLANBrowserCoexistsWithAvahiAndCarrierMDNS(t *testing.T) {
	if os.Getenv("WENDY_LAN_PRIVILEGED_TEST") != "1" {
		t.Skip("requires disposable privileged Linux network namespace")
	}
	suffix := fmt.Sprint(os.Getpid() % 100000)
	peer, hostIF, peerIF := "mb"+suffix, "bh"+suffix, "bn"+suffix
	run := func(program string, args ...string) {
		t.Helper()
		if out, err := exec.Command(program, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v: %s", program, args, err, out)
		}
	}
	defer func() {
		_ = exec.Command("ip", "netns", "del", peer).Run()
		_ = exec.Command("ip", "link", "del", hostIF).Run()
	}()
	run("ip", "netns", "add", peer)
	run("ip", "link", "add", hostIF, "type", "veth", "peer", "name", peerIF)
	run("ip", "link", "set", peerIF, "netns", peer)
	run("ip", "addr", "add", "192.168.41.1/24", "dev", hostIF)
	run("ip", "link", "set", hostIF, "up")
	run("ip", "netns", "exec", peer, "ip", "addr", "add", "192.168.41.22/24", "dev", peerIF)
	run("ip", "netns", "exec", peer, "ip", "link", "set", peerIF, "up")
	run("mkdir", "-p", "/run/dbus")
	run("dbus-daemon", "--system", "--fork")
	run("avahi-daemon", "--no-chroot", "--daemonize")
	defer func() { _ = exec.Command("avahi-daemon", "--kill").Run() }()
	iface, err := net.InterfaceByName(hostIF)
	if err != nil {
		t.Fatal(err)
	}
	_, subnet, _ := net.ParseCIDR("192.168.41.0/24")
	selected := localmesh.PhysicalLANInterface{Name: hostIF, Index: iface.Index, IP: net.ParseIP("192.168.41.1"), Net: subnet}
	// The carrier responder also binds 5353 with REUSEADDR/REUSEPORT and
	// SO_BINDTODEVICE. Hold that same socket alongside Avahi and the browser.
	carrier, err := (&net.ListenConfig{Control: lanSocketControl(hostIF)}).ListenPacket(context.Background(), "udp4", "0.0.0.0:5353")
	if err != nil {
		t.Fatal(err)
	}
	defer carrier.Close()
	carrierMulticast := ipv4.NewPacketConn(carrier)
	if err := carrierMulticast.JoinGroup(iface, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251)}); err != nil {
		t.Fatal(err)
	}
	defer carrierMulticast.LeaveGroup(iface, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251)})
	full := announcement("Camera", 60, 8080, "192.168.41.22")
	full.Id = 0
	serviceType := &dns.Msg{MsgHdr: dns.MsgHdr{Response: true, Authoritative: true}, Answer: []dns.RR{
		&dns.PTR{Hdr: dns.RR_Header{Name: "_services._dns-sd._udp.local.", Rrtype: dns.TypePTR, Class: dns.ClassINET, Ttl: 60}, Ptr: "_http._tcp.local."},
	}}
	fullWire, _ := full.Pack()
	typeWire, _ := serviceType.Pack()
	responder := `import base64,socket,sys
s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM,socket.IPPROTO_UDP)
s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEPORT,1)
s.bind(('0.0.0.0',5353))
s.setsockopt(socket.IPPROTO_IP,socket.IP_ADD_MEMBERSHIP,socket.inet_aton('224.0.0.251')+socket.inet_aton('192.168.41.22'))
packets=[base64.b64decode(x) for x in sys.argv[1:]]
while True:
  data,peer=s.recvfrom(9000)
  for packet in packets: s.sendto(packet,peer)
`
	child := exec.Command("ip", "netns", "exec", peer, "python3", "-u", "-c", responder,
		base64.StdEncoding.EncodeToString(typeWire), base64.StdEncoding.EncodeToString(fullWire))
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	browser := NewLANBrowser(true, false)
	browser.Browse("client", []string{"*"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- browser.runInterface(ctx, selected) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(12 * time.Second)
	found := false
	for time.Now().Before(deadline) {
		if got := browser.cache.Snapshot([]localmesh.PhysicalLANInterface{selected}, time.Now()); len(got) == 1 && got[0].Port == 8080 {
			found = true // service existed before browser startup
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !found {
		t.Fatal("browser did not discover a service already present before startup")
	}
	_ = child.Process.Kill()
	_ = child.Wait()
	goodbye := full.Copy()
	for _, rr := range append(goodbye.Answer, goodbye.Extra...) {
		rr.Header().Ttl = 0
	}
	goodbyeWire, _ := goodbye.Pack()
	sender := `import base64,socket,sys,time
s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM,socket.IPPROTO_UDP)
s.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
s.bind(('192.168.41.22',5353))
s.setsockopt(socket.IPPROTO_IP,socket.IP_MULTICAST_IF,socket.inet_aton('192.168.41.22'))
packet=base64.b64decode(sys.argv[1])
for _ in range(3):
  s.sendto(packet,('224.0.0.251',5353)); time.sleep(0.1)
`
	run("ip", "netns", "exec", peer, "python3", "-c", sender, base64.StdEncoding.EncodeToString(goodbyeWire))
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := browser.cache.Snapshot([]localmesh.PhysicalLANInterface{selected}, time.Now()); len(got) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("physical LAN goodbye did not withdraw browser cache")
}

// The veth carries IPv6 only. The app namespace uses an IPv4 VIP and has
// no default route, so reaching the remote service requires the host relay.
func TestHostDiscoveryIPv6OnlyLink(t *testing.T) {
	app, path := hostDiscoveryNamespace(t)
	suffix := fmt.Sprint(os.Getpid() % 100000)
	peer, hostIF, peerIF := "v6p"+suffix, "v6h"+suffix, "v6n"+suffix
	hostDiscoveryIP(t, "netns", "add", peer)
	t.Cleanup(func() { hostDiscoveryIP(t, "netns", "del", peer) })
	hostDiscoveryIP(t, "link", "add", hostIF, "type", "veth", "peer", "name", peerIF)
	hostDiscoveryIP(t, "link", "set", peerIF, "netns", peer)
	hostDiscoveryIP(t, "-6", "addr", "add", "fe80::4097:1/64", "dev", hostIF, "nodad")
	hostDiscoveryIP(t, "-n", peer, "-6", "addr", "add", "fe80::4097:2/64", "dev", peerIF, "nodad")
	hostDiscoveryIP(t, "link", "set", hostIF, "up")
	hostDiscoveryIP(t, "-n", peer, "link", "set", peerIF, "up")
	peerNS, err := ns.GetNS("/run/netns/" + peer)
	if err != nil {
		t.Fatal(err)
	}
	defer peerNS.Close()
	hostLink, err := net.InterfaceByName(hostIF)
	if err != nil {
		t.Fatal(err)
	}
	hostIP, subnet, _ := net.ParseCIDR("fe80::4097:1/64")
	peerIP := net.ParseIP("fe80::4097:2")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	host := NewLANBrowser(true, false)
	host.Browse("app", []string{"_echo._tcp", "_echo._udp"})
	host.Publish("host/web", LANPublication{Service: PublishSpec{Instance: "Wendy", Type: "_http._tcp", HostPort: 8080},
		Bind: hostIP.String() + "%" + hostIF, Expires: time.Now().Add(time.Minute)})
	hostInterface := localmesh.PhysicalLANInterface{Name: hostIF, Index: hostLink.Index, IP: hostIP, Net: subnet}
	hostDone := make(chan error, 1)
	go func() { hostDone <- host.runInterface(ctx, hostInterface) }()
	defer func() {
		cancel()
		if err := <-hostDone; err != nil {
			t.Error(err)
		}
	}()
	var peerMDNS *lanMDNSSocket
	var peerInterface localmesh.PhysicalLANInterface
	if err := peerNS.Do(func(ns.NetNS) error {
		link, err := net.InterfaceByName(peerIF)
		if err != nil {
			return err
		}
		peerInterface = localmesh.PhysicalLANInterface{Name: peerIF, Index: link.Index, IP: peerIP, Net: subnet}
		peerMDNS, err = newLANMDNSSocket(ctx, link, peerIP, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	defer peerMDNS.conn.Close()
	for _, proto := range []string{"tcp", "udp"} {
		t.Run(proto, func(t *testing.T) {
			var port uint16
			if err := peerNS.Do(func(ns.NetNS) error {
				address := net.JoinHostPort(peerIP.String()+"%"+strconv.Itoa(peerInterface.Index), "0")
				if proto == "tcp" {
					socket, err := net.Listen("tcp6", address)
					if err != nil {
						return err
					}
					t.Cleanup(func() { _ = socket.Close() })
					port = uint16(socket.Addr().(*net.TCPAddr).Port)
					go func() {
						conn, err := socket.Accept()
						if err == nil {
							defer conn.Close()
							_, _ = io.Copy(conn, conn)
						}
					}()
				} else {
					socket, err := net.ListenPacket("udp6", address)
					if err != nil {
						return err
					}
					t.Cleanup(func() { _ = socket.Close() })
					port = uint16(socket.LocalAddr().(*net.UDPAddr).Port)
					go func() {
						var buf [256]byte
						n, addr, err := socket.ReadFrom(buf[:])
						if err == nil {
							_, _ = socket.WriteTo(buf[:n], addr)
						}
					}()
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			remote := NewLANBrowser(true, false)
			remote.Publish("peer/"+proto, LANPublication{Service: PublishSpec{Instance: "Peer", Type: "_echo._" + proto, HostPort: port},
				Expires: time.Now().Add(time.Minute)})
			send, err := packMDNSAnnouncements(remote.publicationRecords(peerInterface, time.Now()))
			if err != nil {
				t.Fatal(err)
			}
			var service LANService
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) && service.Port == 0 {
				for _, packet := range send {
					if err := peerMDNS.write(packet, peerMDNS.group); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(25 * time.Millisecond)
				for _, candidate := range host.cache.Snapshot([]localmesh.PhysicalLANInterface{hostInterface}, time.Now()) {
					if candidate.Protocol == proto {
						service = candidate
						break
					}
				}
			}
			if service.Port != port || !service.Address.Equal(peerIP) {
				t.Fatalf("invalid IPv6 observation: %+v", service)
			}
			project, closeProjector, err := NewLANVIPProjector(path, func(err error) { t.Log(err) })
			if err != nil {
				t.Fatal(err)
			}
			defer closeProjector()
			records := project([]LANService{service})
			if len(records) != 4 {
				t.Fatalf("missing IPv6-to-IPv4 relay: %v", records)
			}
			a, ok := records[3].(*dns.A)
			if !ok || records[1].(*dns.SRV).Target != a.Hdr.Name || !slices.Contains(records[2].(*dns.TXT).Txt, "wendy-source=host") {
				t.Fatalf("wrong projected endpoint or source: %v", records)
			}
			var conn net.Conn
			if err := app.Do(func(ns.NetNS) error {
				var err error
				conn, err = net.DialTimeout(proto+"4", net.JoinHostPort(a.A.String(), strconv.Itoa(int(port))), time.Second)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			if _, err := io.WriteString(conn, "ipv6-only"); err != nil {
				t.Fatal(err)
			}
			var reply [9]byte
			if _, err := io.ReadFull(conn, reply[:]); err != nil || string(reply[:]) != "ipv6-only" {
				t.Fatalf("IPv6 relay replied %q: %v", reply, err)
			}
		})
	}
	query := new(dns.Msg)
	query.SetQuestion("_http._tcp.local.", dns.TypePTR)
	query.RecursionDesired = false
	wire, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if err := peerMDNS.write(wire, peerMDNS.group); err != nil {
		t.Fatal(err)
	}
	_ = peerMDNS.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for {
		var buf [9000]byte
		n, _, sender, err := peerMDNS.read(buf[:])
		if err != nil {
			t.Fatalf("IPv6-only peer did not receive host mDNS: %v", err)
		}
		var reply dns.Msg
		if !sender.(*net.UDPAddr).IP.Equal(hostIP) || reply.Unpack(buf[:n]) != nil || !reply.Response {
			continue
		}
		for _, rr := range append(reply.Answer, reply.Extra...) {
			if a, ok := rr.(*dns.AAAA); ok && a.AAAA.Equal(hostIP) {
				return
			}
		}
	}
}

// Unicast queries to the host's own address belong to the host responder.
// Host discovery starting after Avahi must not take them, in either family.
func TestHostDiscoveryLeavesUnicastQueriesToAvahi(t *testing.T) {
	if os.Getenv("WENDY_LAN_PRIVILEGED_TEST") != "1" {
		t.Skip("requires disposable privileged Linux network namespace")
	}
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprint(os.Getpid() % 100000)
	peer, hostIF, peerIF := "up"+suffix, "uh"+suffix, "un"+suffix
	hostDiscoveryIP(t, "netns", "add", peer)
	t.Cleanup(func() { _ = exec.Command("ip", "netns", "del", peer).Run() })
	hostDiscoveryIP(t, "link", "add", hostIF, "type", "veth", "peer", "name", peerIF)
	t.Cleanup(func() { _ = exec.Command("ip", "link", "del", hostIF).Run() })
	hostDiscoveryIP(t, "link", "set", peerIF, "netns", peer)
	hostDiscoveryIP(t, "addr", "add", "192.168.43.1/24", "dev", hostIF)
	hostDiscoveryIP(t, "-6", "addr", "add", "fd43::1/64", "dev", hostIF, "nodad")
	hostDiscoveryIP(t, "link", "set", hostIF, "up")
	hostDiscoveryIP(t, "-n", peer, "addr", "add", "192.168.43.2/24", "dev", peerIF)
	hostDiscoveryIP(t, "-n", peer, "-6", "addr", "add", "fd43::2/64", "dev", peerIF, "nodad")
	hostDiscoveryIP(t, "-n", peer, "link", "set", peerIF, "up")
	_ = os.MkdirAll("/run/dbus", 0o755)
	_ = exec.Command("dbus-daemon", "--system", "--fork").Run()
	if out, err := exec.Command("avahi-daemon", "--no-chroot", "--daemonize").CombinedOutput(); err != nil {
		t.Fatalf("avahi-daemon: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("avahi-daemon", "--kill").Run() })
	peerNS, err := ns.GetNS("/run/netns/" + peer)
	if err != nil {
		t.Fatal(err)
	}
	defer peerNS.Close()
	ask := func(server string) error {
		return peerNS.Do(func(ns.NetNS) error {
			// Avahi answers each family's own address record by default.
			qtype := dns.TypeA
			if strings.HasPrefix(server, "[") {
				qtype = dns.TypeAAAA
			}
			query := new(dns.Msg)
			query.SetQuestion(hostname+".local.", qtype)
			query.RecursionDesired = false
			client := dns.Client{Net: "udp", Timeout: 500 * time.Millisecond}
			reply, _, err := client.Exchange(query, server)
			if err == nil && len(reply.Answer) == 0 {
				err = fmt.Errorf("no answer from %s", server)
			}
			return err
		})
	}
	servers := []string{"192.168.43.1:5353", "[fd43::1]:5353"}
	for _, server := range servers {
		deadline := time.Now().Add(15 * time.Second)
		for ask(server) != nil {
			if time.Now().After(deadline) {
				t.Fatalf("Avahi never answered unicast at %s", server)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}

	link, err := net.InterfaceByName(hostIF)
	if err != nil {
		t.Fatal(err)
	}
	browser := NewLANBrowser(true, false)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 2)
	for _, address := range []string{"192.168.43.1/24", "fd43::1/64"} {
		ip, subnet, _ := net.ParseCIDR(address)
		selected := localmesh.PhysicalLANInterface{Name: hostIF, Index: link.Index, IP: ip, Net: subnet}
		go func() { done <- browser.runInterface(ctx, selected) }()
	}
	defer func() { cancel(); <-done; <-done }()
	time.Sleep(time.Second)
	for _, server := range servers {
		for try := 0; try < 3; try++ {
			if err := ask(server); err != nil {
				t.Fatalf("unicast query %d to %s failed while host discovery runs: %v", try+1, server, err)
			}
		}
	}
}
