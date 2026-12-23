//go:build linux

package meshcatalog

import (
	"context"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A client that subscribes once and then only receives must keep its flow:
// upstream replies count as activity.
func TestRelayUDPKeepsOneWayStreamPastIdleWindow(t *testing.T) {
	idle := endpointUDPIdle
	endpointUDPIdle = 150 * time.Millisecond
	t.Cleanup(func() { endpointUDPIdle = idle })

	upstream, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	const sent = 12
	go func() {
		buf := make([]byte, 64)
		_, client, err := upstream.ReadFromUDP(buf)
		if err != nil {
			return
		}
		for i := 0; i < sent; i++ {
			_, _ = upstream.WriteToUDP([]byte{byte(i)}, client)
			time.Sleep(50 * time.Millisecond)
		}
	}()

	relay, err := openRelayUDPSocket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		relayUDP(ctx, relay, func(context.Context) (net.Conn, error) {
			return net.Dial("udp4", upstream.LocalAddr().String())
		}, nil)
	}()
	defer func() { cancel(); _ = relay.Close(); <-done }()

	client, err := net.DialUDP("udp4", nil, relay.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Write([]byte("subscribe")); err != nil {
		t.Fatal(err)
	}
	received := 0
	buf := make([]byte, 64)
	for received < sent {
		_ = client.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := client.Read(buf); err != nil {
			break
		}
		received++
	}
	if received != sent {
		t.Fatalf("received %d of %d one-way packets; the relay dropped the flow while upstream was still sending", received, sent)
	}
}

// A flow silent in both directions still closes, so the next datagram dials
// a new upstream.
func TestRelayUDPClosesFlowSilentBothWays(t *testing.T) {
	idle := endpointUDPIdle
	endpointUDPIdle = 100 * time.Millisecond
	t.Cleanup(func() { endpointUDPIdle = idle })

	upstream, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	relay, err := openRelayUDPSocket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dials := make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		relayUDP(ctx, relay, func(context.Context) (net.Conn, error) {
			dials <- struct{}{}
			return net.Dial("udp4", upstream.LocalAddr().String())
		}, nil)
	}()
	defer func() { cancel(); _ = relay.Close(); <-done }()

	client, err := net.DialUDP("udp4", nil, relay.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, _ = client.Write([]byte("first"))
	time.Sleep(4 * endpointUDPIdle)
	_, _ = client.Write([]byte("second"))
	deadline := time.After(time.Second)
	for got := 0; got < 2; got++ {
		select {
		case <-dials:
		case <-deadline:
			t.Fatalf("dialed %d upstream flows, want 2: an idle flow was kept", got)
		}
	}
}

// An endpoint with an admission check relays only traffic addressed to an
// admitted destination; other connections and flows get nothing back.
func TestFilteredEndpointAdmitsOnlyAllowedDestinations(t *testing.T) {
	only := netip.MustParseAddr("127.0.0.1")
	admit := func(local netip.Addr, _ int) bool { return local.Unmap() == only }
	for _, protocol := range []string{"tcp", "udp"} {
		t.Run(protocol, func(t *testing.T) {
			backend := startEcho(t, protocol)
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := listener.Addr().(*net.TCPAddr).Port
			_ = listener.Close()
			address := net.JoinHostPort("0.0.0.0", strconv.Itoa(port))
			closeEndpoint, err := OpenFilteredEndpoint(protocol+"4", address, nil, func(ctx context.Context) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, protocol, backend)
			}, admit)
			if err != nil {
				t.Fatal(err)
			}
			defer closeEndpoint()
			for _, tt := range []struct {
				host string
				want bool
			}{{"127.0.0.1", true}, {"127.0.0.2", false}} {
				if got := echoes(t, protocol, net.JoinHostPort(tt.host, strconv.Itoa(port))); got != tt.want {
					t.Errorf("%s via %s relayed = %v, want %v", protocol, tt.host, got, tt.want)
				}
			}
		})
	}
}

func startEcho(t *testing.T, protocol string) string {
	t.Helper()
	if protocol == "tcp" {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go func() { defer conn.Close(); _, _ = io.Copy(conn, conn) }()
			}
		}()
		return listener.Addr().String()
	}
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = conn.WriteTo(buf[:n], from)
		}
	}()
	return conn.LocalAddr().String()
}

func echoes(t *testing.T, protocol, address string) bool {
	t.Helper()
	conn, err := net.DialTimeout(protocol, address, time.Second)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err := conn.Write([]byte("ping")); err != nil {
		return false
	}
	buf := make([]byte, 4)
	n, err := io.ReadFull(conn, buf)
	return err == nil && n == 4 && string(buf) == "ping"
}

// Admission learns the interface each client arrived on, for TCP from the
// accepted connection and for UDP from the datagram. Loopback clients arrive
// on lo, so lo's index must reach the check, through a dual-stack listener too.
func TestFilteredEndpointReportsIngressInterface(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skip("no loopback interface")
	}
	for _, tt := range []struct{ protocol, listen, dial string }{
		{"tcp4", "127.0.0.1", "127.0.0.1"}, {"tcp6", "::1", "::1"}, {"tcp", "::", "127.0.0.1"}, {"tcp", "::", "::1"},
		{"udp4", "127.0.0.1", "127.0.0.1"}, {"udp6", "::1", "::1"}, {"udp", "::", "127.0.0.1"}, {"udp", "::", "::1"},
	} {
		t.Run(tt.protocol+"/"+tt.listen+"/"+tt.dial, func(t *testing.T) {
			base := strings.TrimRight(tt.protocol, "46")
			backend := startEcho(t, base)
			seen := make(chan int, 4)
			probe, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := probe.Addr().(*net.TCPAddr).Port
			_ = probe.Close()
			closeEndpoint, err := OpenFilteredEndpoint(tt.protocol, net.JoinHostPort(tt.listen, strconv.Itoa(port)), nil,
				func(ctx context.Context) (net.Conn, error) { return (&net.Dialer{}).DialContext(ctx, base, backend) },
				func(_ netip.Addr, ifindex int) bool { seen <- ifindex; return true })
			if err != nil {
				t.Fatal(err)
			}
			defer closeEndpoint()
			if !echoes(t, base, net.JoinHostPort(tt.dial, strconv.Itoa(port))) {
				t.Fatal("admitted client was not relayed")
			}
			if got := <-seen; got != lo.Index {
				t.Fatalf("admission saw ifindex %d, want lo (%d)", got, lo.Index)
			}
		})
	}
}
