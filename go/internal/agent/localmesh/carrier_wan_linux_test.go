//go:build linux

package localmesh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"testing"
	"time"

	quic "github.com/quic-go/quic-go"
	"github.com/wendylabsinc/WendyOS/go/babel"
	"golang.org/x/sys/unix"
)

// A pair of Linux TCP stacks sends a verified payload through the production
// TUN sender, real QUIC and production IP assembler. The IPv6 test packets
// contain the original IPv4 packets, as they do on a borrowed WAN link.
func TestBorrowedWANOverNativeTCP(t *testing.T) {
	if os.Getenv("WENDY_WAN_TCP_ISOLATED_TEST") != "1" {
		t.Skip("requires isolated Linux network namespaces and CAP_NET_ADMIN")
	}
	run := func(t testing.TB, binary string, args ...string) {
		t.Helper()
		if output, err := exec.Command(binary, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v: %s", binary, args, err, output)
		}
	}
	type endpoint struct {
		ns, link, underlay, inner string
		mesh                      netip.Addr
		tun                       *os.File
	}
	a := endpoint{ns: "wan-sender", link: "wan-s", underlay: "192.0.2.1", inner: "198.18.0.1", mesh: netip.MustParseAddr("fd99::1")}
	b := endpoint{ns: "wan-borrower", link: "wan-b", underlay: "192.0.2.2", inner: "198.18.0.2", mesh: netip.MustParseAddr("fd99::2")}
	for _, e := range []*endpoint{&a, &b} {
		run(t, "ip", "netns", "add", e.ns)
		t.Cleanup(func() { _ = exec.Command("ip", "netns", "del", e.ns).Run() })
		run(t, "ip", "-n", e.ns, "link", "set", "lo", "up")
	}
	run(t, "ip", "link", "add", a.link, "type", "veth", "peer", "name", b.link)
	for _, e := range []*endpoint{&a, &b} {
		run(t, "ip", "link", "set", e.link, "netns", e.ns)
		run(t, "ip", "-n", e.ns, "addr", "add", e.underlay+"/24", "dev", e.link)
		run(t, "ip", "-n", e.ns, "link", "set", e.link, "up")
	}
	payload := make([]byte, 2<<20)
	for i := range payload {
		payload[i] = byte(i*17 + i/257)
	}
	want := sha256.Sum256(payload)
	boardA, boardB := testCredentials(t)
	serverTLS, err := boardA.PeerTLS(boardB.Device)
	if err != nil {
		t.Fatal(err)
	}
	clientTLS, err := boardB.PeerTLS(boardA.Device)
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range []struct {
		name string
		slot [2]string
		tun  bool
	}{
		{name: "steady"},
		{name: "reverse-bursts", slot: [2]string{"80ms", "80ms"}},
		{name: "reverse-variable-delay", slot: [2]string{"60ms", "220ms"}},
		{name: "inner-ack-bursts", slot: [2]string{"80ms", "80ms"}, tun: true},
	} {
		t.Run(profile.name, func(t *testing.T) {
			for _, e := range []*endpoint{&a, &b} {
				args := []string{"netns", "exec", e.ns, "tc", "qdisc", "replace", "dev", e.link,
					"root", "netem", "delay", "18ms", "rate", "18Mbit", "limit", "1000"}
				if profile.slot[0] != "" && !profile.tun && e.ns == b.ns {
					args = append(args, "slot", profile.slot[0], profile.slot[1])
				}
				run(t, "ip", args...)
			}
			for _, enabled := range []bool{false, true, true, false} {
				t.Run(fmt.Sprintf("wait=%t", enabled), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
					defer cancel()
					for _, e := range []*endpoint{&a, &b} {
						e.tun = openWANTestTUN(t, e.ns)
						defer e.tun.Close()
						run(t, "ip", "-n", e.ns, "addr", "add", e.inner+"/24", "dev", "wan-inner")
						run(t, "ip", "-n", e.ns, "link", "set", "wan-inner", "mtu", fmt.Sprint(TunnelMTU-40), "up")
						if profile.tun && e.ns == b.ns {
							// Delay only the packets entering Wendy from the borrower's TCP
							// stack. QUIC's own ACKs still use the steady underlay.
							run(t, "ip", "netns", "exec", e.ns, "tc", "qdisc", "replace", "dev", "wan-inner",
								"root", "netem", "delay", "2ms", "slot", profile.slot[0], profile.slot[1])
						}
					}
					udpA := carrierUDPAt(t, a.ns, "udp4", a.underlay+":0")
					udpB := carrierUDPAt(t, b.ns, "udp4", b.underlay+":0")
					transportA, transportB := &quic.Transport{Conn: udpA}, &quic.Transport{Conn: udpB}
					defer transportA.Close()
					defer transportB.Close()
					listener, err := transportA.Listen(serverTLS, QUICConfig())
					if err != nil {
						t.Fatal(err)
					}
					defer listener.Close()
					connB, err := transportB.Dial(ctx, udpA.LocalAddr(), clientTLS, QUICConfig())
					if err != nil {
						t.Fatal(err)
					}
					defer connB.CloseWithError(0, "done")
					connA, err := listener.Accept(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer connA.CloseWithError(0, "done")

					// Prime the actual QUIC PMTU before measuring whole 1320-byte packets.
					if err := waitWANTestMTU(ctx, connA, connB); err != nil {
						t.Fatal(err)
					}
					if err := waitWANTestMTU(ctx, connB, connA); err != nil {
						t.Fatal(err)
					}
					txA := startWANTestRelay(ctx, a.tun, a.mesh, b.mesh, connA, enabled)
					startWANTestRelay(ctx, b.tun, b.mesh, a.mesh, connB, enabled)

					var listenerTCP net.Listener
					err = inCarrierNamespace(a.ns, func() error {
						var err error
						listenerTCP, err = net.Listen("tcp4", a.inner+":0")
						return err
					})
					if err != nil {
						t.Fatal(err)
					}
					server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						_, _ = io.Copy(w, bytes.NewReader(payload))
					})}
					go func() { _ = server.Serve(listenerTCP) }()
					defer server.Close()
					client := &http.Client{Transport: &http.Transport{
						DialContext: func(ctx context.Context, network, address string) (conn net.Conn, err error) {
							err = inCarrierNamespace(b.ns, func() error {
								var dialErr error
								conn, dialErr = (&net.Dialer{}).DialContext(ctx, network, address)
								return dialErr
							})
							return
						},
						DisableKeepAlives: true,
					}}
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listenerTCP.Addr().String(), nil)
					if err != nil {
						t.Fatal(err)
					}
					start := time.Now()
					resp, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					sum := sha256.New()
					count, err := io.Copy(sum, resp.Body)
					elapsed := time.Since(start)
					if err != nil || count != int64(len(payload)) || !bytes.Equal(sum.Sum(nil), want[:]) {
						t.Fatalf("bytes=%d err=%v", count, err)
					}
					stats := txA.snapshot()
					t.Logf("wait=%t bytes=%d seconds=%.3f Mbit/s=%.3f admitted=%d drops=%d waits=%d accepted_waits=%d fragmented=%d",
						enabled, count, elapsed.Seconds(), float64(count)*8/elapsed.Seconds()/1e6,
						stats.WholePackets, stats.QueueDrops, stats.QueueWaits, stats.QueueWaitAccepted, stats.FragmentedPackets)
				})
			}
		})
	}
}

func openWANTestTUN(t *testing.T, ns string) *os.File {
	t.Helper()
	var tun *os.File
	err := inCarrierNamespace(ns, func() error {
		fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		req, err := unix.NewIfreq("wan-inner")
		if err == nil {
			req.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
			err = unix.IoctlIfreq(fd, unix.TUNSETIFF, req)
		}
		if err != nil {
			unix.Close(fd)
			return err
		}
		tun = os.NewFile(uintptr(fd), "wan-inner")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tun
}

func waitWANTestMTU(ctx context.Context, tx, rx *quic.Conn) error {
	for {
		capacity, err := tx.CurrentMaxDatagramPayloadSize()
		if err != nil || capacity >= WholeIPDatagramLimit {
			return err
		}
		if err := tx.TrySendDatagram([]byte{0}); err != nil {
			return err
		}
		if _, err := rx.ReceiveDatagram(ctx); err != nil {
			return err
		}
	}
}

// The read loop adds the kernel IP-in-IP envelope before running the
// production per-peer TUN worker. The matching receive loop strips the
// envelope after the production assembler completes the packet.
func startWANTestRelay(ctx context.Context, tun *os.File, self, peer netip.Addr, conn *quic.Conn, enabled bool) *carrierIPSender {
	tx := &carrierIPSender{sender: conn, negotiated: WholeIPDatagramLimit}
	link := &quicNodeLink{conn: conn, sendIP: tx, receiveIP: WholeIPDatagramLimit}
	n := &Node{waitBorrowed: enabled, forwardRoutes: []babel.Route{{Prefix: netip.PrefixFrom(peer, 128), Link: 1}}}
	p := &nodePeer{id: 1, transport: "nan", link: link, tun: wanTestIPIPReader{tun, self, peer}}
	go func() { _ = n.readTUN(ctx, p) }()
	go func() {
		assembler := &IPAssembler{wholeIP: true}
		for {
			data, err := assembler.receiveDatagram(ctx, conn.ReceiveDatagram)
			if err != nil {
				return
			}
			packet, err := assembler.Receive(data, time.Now())
			if err != nil {
				return
			}
			if len(packet) > 40 && packet[6] == 4 {
				if _, err := tun.Write(packet[40:]); err != nil {
					return
				}
			}
		}
	}()
	return tx
}

type wanTestIPIPReader struct {
	*os.File
	self, peer netip.Addr
}

func (r wanTestIPIPReader) Read(packet []byte) (int, error) {
	if len(packet) < 40 {
		return 0, errors.New("IPv6 header capacity")
	}
	size, err := r.File.Read(packet[40:])
	if err != nil {
		return 0, err
	}
	clear(packet[:40])
	packet[0], packet[6], packet[7] = 0x60, 4, 64
	binary.BigEndian.PutUint16(packet[4:6], uint16(size))
	copy(packet[8:24], r.self.AsSlice())
	copy(packet[24:40], r.peer.AsSlice())
	return size + 40, nil
}
