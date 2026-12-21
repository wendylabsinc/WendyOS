//go:build linux

package meshcatalog

import (
	"context"
	"net"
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
		})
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
		})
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
