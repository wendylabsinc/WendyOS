package services

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/interceptor"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshingress"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/agent/mtls"
	"github.com/wendylabsinc/wendy/go/internal/agent/udpmessage"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Redirect the registry's admitted private container endpoint to the test UDP
// socket. Keep the same token and revocation checks as production.
type loopbackUDPIngress struct {
	*meshingress.Registry
	address netip.AddrPort
}

func (a loopbackUDPIngress) WithAuthorizedUDPToken(port uint16, token uint64, send func(netip.AddrPort) error) error {
	return a.Registry.WithAuthorizedUDPToken(port, token, func(netip.AddrPort) error { return send(a.address) })
}

func TestAppPrefersAuthenticatedLANWithMeshRouteAvailable(t *testing.T) {
	target := appTestMeshDevice(t)
	clientID, err := meshid.ParseDevice(target.Tenant(), "33333333-3333-4333-8333-333333333333")
	if err != nil {
		t.Fatal(err)
	}
	ca, issue := newRPCPolicyIssuer(t)
	cert, key := issue(2, "", target.Principal())
	src, srcKey := issue(3, "", clientID.Principal())
	scope := certs.Scope{TenantUUID: target.Tenant().String()}
	server, err := mtls.NewServer(cert, ca, key, zap.NewNop(), time.Time{}, scope, interceptor.OrgModeStrict)
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	service := NewMeshService(zap.NewNop(), t.TempDir(), scope)
	registry := meshingress.NewRegistry()
	if err := registry.Claim("fixture", 9000, "10.1.2.3", 1234); err != nil {
		t.Fatal(err)
	}
	service.SetIngressAuthorizer(registry)
	service.dialLocal = func(_ string, _ time.Duration) (net.Conn, error) {
		client, target := net.Pipe()
		go func() {
			defer target.Close()
			_, _ = io.Copy(target, target)
		}()
		return client, nil
	}
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		buf := make([]byte, 65535)
		for {
			n, addr, err := udp.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if _, err = udp.WriteToUDP(buf[:n], addr); err != nil {
				return
			}
		}
	}()
	if err := registry.ClaimUDPForApp("fixture", "fixture", 9000, "10.1.2.3", 1234); err != nil {
		t.Fatal(err)
	}
	messages := udpmessage.NewManager()
	defer messages.Close()
	service.SetUDPIngress(loopbackUDPIngress{registry, udp.LocalAddr().(*net.UDPAddr).AddrPort()}, messages)
	pb.RegisterWendyMeshServiceServer(server, service)
	go server.Serve(lis)
	defer server.Stop()
	d := NewMeshDialer(zap.NewNop(), src, srcKey, ca, nil)
	var routed atomic.Int32
	d.SetLocalMeshDialer(func(context.Context, meshid.Device, uint16) (net.Conn, error) {
		routed.Add(1)
		return nil, meshsession.ErrDenied
	})
	app := NewMeshAppDialer(d)
	app.lan.rows = []models.LANDevice{{IsMTLS: true, PrincipalURI: target.Principal(), IPAddress: "192.0.2.5", Port: 50052}}
	app.lan.expires = time.Now().Add(time.Hour)
	app.connectLAN = func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", lis.Addr().String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, mode, err := app.DialDevice(ctx, target, 9000)
	if err != nil || mode != "lan-direct" {
		t.Fatalf("TCP %s %v", mode, err)
	}
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write([]byte("lan")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 3)
	if _, err := io.ReadFull(conn, b); err != nil || string(b) != "lan" {
		t.Fatalf("reply %q %v", b, err)
	}
	conn.Close()
	if _, _, err = app.DialDevice(ctx, target, 9001); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unpublished TCP: %v", err)
	}
	ep, err := messages.Open(target, func(send func() error) error { return send() })
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	opts := meshsession.UDPOptions{Endpoint: ep}
	if _, err := app.DialUDPOnLAN(ctx, target, 9001, opts); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unpublished UDP: %v", err)
	}
	setup, endSetup := context.WithCancel(ctx)
	flow, err := app.DialUDPOnLAN(setup, target, 9000, opts)
	endSetup()
	if err != nil {
		t.Fatal(err)
	}
	defer flow.Close()
	payloads := [][]byte{nil, []byte("lan"), bytes.Repeat([]byte{42}, 8192)}
	// Darwin limits local UDP socket writes below the IPv4 protocol maximum.
	if runtime.GOOS == "linux" {
		payloads = append(payloads, bytes.Repeat([]byte{42}, udpmessage.MaxMessageSize))
	}
	for _, payload := range payloads {
		if err := flow.Send(payload); err != nil {
			t.Fatal(err)
		}
		msg, err := flow.Receive(ctx)
		if err != nil {
			t.Fatalf("UDP %d bytes: %v", len(payload), err)
		}
		equal := bytes.Equal(payload, msg.Payload)
		msg.Release()
		if !equal {
			t.Fatalf("corrupt UDP reply, size %d", len(payload))
		}
	}
	if routed.Load() != 0 {
		t.Fatal("routed despite direct LAN or port denial")
	}
	// A second enrolled UUID advertised at this same address cannot use
	// the receiver's certificate. Only the already-authorized mesh fallback runs.
	wrong, err := meshid.ParseDevice(target.Tenant(), "44444444-4444-4444-8444-444444444444")
	if err != nil {
		t.Fatal(err)
	}
	app.lan.rows = append(app.lan.rows, models.LANDevice{IsMTLS: true, PrincipalURI: wrong.Principal(), IPAddress: "192.0.2.5", Port: 50052})
	if _, _, err := app.DialDevice(ctx, wrong, 9000); !errors.Is(err, meshsession.ErrDenied) || routed.Load() != 1 {
		t.Fatalf("wrong certificate accepted or unexpected fallback: %v", err)
	}

	d.UpdateIdentity("", "", "")
	retirement, cancelRetirement := context.WithTimeout(ctx, time.Second)
	defer cancelRetirement()
	if _, err := flow.Receive(retirement); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("UDP flow survived enrollment retirement: %v", err)
	}
	d.UpdateIdentity(src, srcKey, ca)
	app.connectLAN = func(context.Context, netip.AddrPort) (net.Conn, error) { return nil, meshsession.ErrNoRoute }
	if _, _, err := app.DialDevice(ctx, target, 9000); !errors.Is(err, meshsession.ErrDenied) || routed.Load() != 2 {
		t.Fatalf("missing mesh fallback: %v", err)
	}
}
