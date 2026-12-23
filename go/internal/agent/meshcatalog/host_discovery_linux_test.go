//go:build linux

package meshcatalog

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/miekg/dns"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

func hostDiscoveryNamespace(t *testing.T) (ns.NetNS, string) {
	t.Helper()
	if os.Getenv("WENDY_LAN_PRIVILEGED_TEST") != "1" {
		t.Skip("requires a disposable privileged Linux container")
	}
	name := fmt.Sprintf("svc%d", os.Getpid())
	hostDiscoveryIP(t, "netns", "add", name)
	t.Cleanup(func() { hostDiscoveryIP(t, "netns", "del", name) })
	hostDiscoveryIP(t, "-n", name, "link", "set", "lo", "up")
	path := "/run/netns/" + name
	n, err := ns.GetNS(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.Close() })
	return n, path
}

func hostDiscoveryIP(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
		t.Fatalf("ip %v: %v: %s", args, err, out)
	}
}

func TestHostBrowseVIPHandsOutOnlyAdvertisedEndpoint(t *testing.T) {
	app, path := hostDiscoveryNamespace(t)
	loopback, err := net.InterfaceByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	project, close, err := NewLANVIPProjector(path, func(err error) { t.Log(err) })
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	for _, protocol := range []string{"tcp", "udp"} {
		t.Run(protocol, func(t *testing.T) {
			var port int
			if protocol == "tcp" {
				listener, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				port = listener.Addr().(*net.TCPAddr).Port
				go func() {
					conn, err := listener.Accept()
					if err == nil {
						defer conn.Close()
						_, _ = io.Copy(conn, conn)
					}
				}()
			} else {
				server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					t.Fatal(err)
				}
				defer server.Close()
				port = server.LocalAddr().(*net.UDPAddr).Port
				go func() {
					buf := make([]byte, 128)
					n, src, err := server.ReadFromUDP(buf)
					if err == nil {
						_, _ = server.WriteToUDP(buf[:n], src)
					}
				}()
			}
			source := net.IPv4(127, 0, 0, 1)
			typ := "_echo._" + protocol
			name := "test." + typ + ".local."
			target := "host.local."
			h := func(name string, typ uint16) dns.RR_Header {
				return dns.RR_Header{Name: name, Rrtype: typ, Class: dns.ClassINET, Ttl: 30}
			}
			service := LANService{
				Address: source, Interface: localmesh.PhysicalLANInterface{Name: "lo", Index: loopback.Index},
				Port: uint16(port), Protocol: protocol, Expires: time.Now().Add(time.Minute),
				Records: []dns.RR{
					&dns.PTR{Hdr: h(typ+".local.", dns.TypePTR), Ptr: name},
					&dns.SRV{Hdr: h(name, dns.TypeSRV), Port: uint16(port), Target: target},
					&dns.TXT{Hdr: h(name, dns.TypeTXT), Txt: []string{"test=host"}},
					&dns.A{Hdr: h(target, dns.TypeA), A: source},
				},
			}
			records := project([]LANService{service})
			if len(records) != 4 {
				t.Fatalf("got %v", records)
			}
			ip := records[3].(*dns.A)
			srv := records[1].(*dns.SRV)
			if srv.Target != ip.Hdr.Name || ip.A.Equal(source) || srv.Port != uint16(port) {
				t.Fatalf("unexpected projected DNS response: %v", records)
			}
			dial := func(proto string, port int) (net.Conn, error) {
				var conn net.Conn
				err := app.Do(func(ns.NetNS) error {
					var dialErr error
					conn, dialErr = net.DialTimeout(proto, net.JoinHostPort(ip.A.String(), strconv.Itoa(port)), time.Second)
					return dialErr
				})
				return conn, err
			}
			conn, err := dial(protocol, port)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			want := "endpoint"
			if _, err := io.WriteString(conn, want); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, len(want))
			if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != want {
				t.Fatalf("read %q, err=%v", buf, err)
			}
			if conn, err := dial("tcp", (port+1)%65535+1); err == nil {
				conn.Close()
				t.Fatal("an unadvertised port was admitted")
			}
			service.Expires = time.Now().Add(-time.Second)
			if got := project([]LANService{service}); len(got) != 0 {
				t.Fatalf("expired service was projected: %v", got)
			}
			if protocol == "tcp" {
				if _, err := conn.Read(buf); err != io.EOF {
					t.Fatalf("expired relay is still open: %v", err)
				}
			}
		})
	}
}

func TestHostAnnouncementBindScope(t *testing.T) {
	browser := NewLANBrowser(true, true)
	now := time.Now()
	dnsSpec := PublishSpec{AppID: "com.example.test", ServiceID: "web", Type: "_http._tcp", Instance: "Web", HostPort: 18080}
	browser.Publish("app/web", LANPublication{Service: dnsSpec, Bind: "192.0.2.8", Expires: now.Add(time.Minute)})
	other := localmesh.PhysicalLANInterface{IP: net.ParseIP("192.0.2.9")}
	if records := browser.publicationRecords(other, now); len(records) != 0 {
		t.Fatalf("other interface received %v", records)
	}
	match := localmesh.PhysicalLANInterface{IP: net.ParseIP("192.0.2.8")}
	if records := browser.publicationRecords(match, now); len(records) != 4 || records[1].(*dns.SRV).Port != 18080 {
		t.Fatalf("unexpected matching records %v", records)
	}
	q := new(dns.Msg)
	q.SetQuestion("_http._tcp.local.", dns.TypePTR)
	if response := AnswerMDNS(q, browser.publicationRecords(match, now)); response == nil || len(response.Extra) != 3 {
		t.Fatal("host responder did not answer the service query")
	}
	browser.Publish("app/web", LANPublication{})
	if records := browser.publicationRecords(match, now); len(records) != 0 {
		t.Fatalf("withdrawn service leaked %v", records)
	}
}

func TestHostDirectTCPBindAddress(t *testing.T) {
	upstream, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	go func() {
		if conn, err := upstream.Accept(); err == nil {
			defer conn.Close()
			_, _ = io.WriteString(conn, "host port")
		}
	}()
	portProbe, err := net.Listen("tcp4", "127.0.0.2:0")
	if err != nil {
		t.Fatal(err)
	}
	port := portProbe.Addr().(*net.TCPAddr).Port
	_ = portProbe.Close()
	address := net.JoinHostPort("127.0.0.2", strconv.Itoa(port))
	close, err := OpenEndpoint("tcp", address, nil, func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", upstream.Addr().String())
	})
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	client, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))
	if result, err := io.ReadAll(client); err != nil || string(result) != "host port" {
		t.Fatalf("host port returned %q: %v", result, err)
	}
	if other, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second); err == nil {
		other.Close()
		t.Fatal("listener escaped its bind address")
	}
}
