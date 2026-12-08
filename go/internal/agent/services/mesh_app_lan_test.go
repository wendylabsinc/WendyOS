package services

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"go.uber.org/zap"
)

func TestAppLANDialPaths(t *testing.T) {
	peer := appTestMeshDevice(t)
	source, err := meshid.ParseDevice(peer.Tenant(), "33333333-3333-4333-8333-333333333333")
	if err != nil {
		t.Fatal(err)
	}
	ca, issue := newRPCPolicyIssuer(t)
	cert, key := issue(3, "", source.Principal())
	app := NewMeshAppDialer(NewMeshDialer(zap.NewNop(), cert, key, ca, nil))
	app.lanClient.Store(new(meshsession.Client))
	app.lan.rows = []models.LANDevice{
		{IsMTLS: true, PrincipalURI: source.Principal(), IPAddress: "192.0.2.1", Port: 50052},
		{IsMTLS: true, PrincipalURI: peer.Principal(), IPAddress: "192.0.2.5", Addresses: []string{"192.0.2.5", "192.0.2.6"}, Port: 50052},
	}
	app.lan.expires = time.Now().Add(time.Hour)
	for _, udp := range []bool{false, true} {
		var attempts []netip.AddrPort
		wantPort := uint16(meshsession.TLSPort)
		if udp {
			wantPort = meshsession.Port
		}
		open := func(_ context.Context, _ *meshsession.Client, addr netip.AddrPort) (bool, error) {
			attempts = append(attempts, addr)
			if len(attempts) == 1 {
				return false, meshsession.ErrNoRoute
			}
			return true, nil
		}
		ok, err := dialLANApplication(context.Background(), app, peer, 9000, udp, open)
		if err != nil || !ok || len(attempts) != 2 || attempts[0] != netip.AddrPortFrom(netip.MustParseAddr("192.0.2.5"), wantPort) || attempts[1] != netip.AddrPortFrom(netip.MustParseAddr("192.0.2.6"), wantPort) {
			t.Fatalf("udp=%v attempts=%v result=%v %v", udp, attempts, ok, err)
		}
		attempts = nil
		_, err = dialLANApplication(context.Background(), app, peer, 9001, udp, func(_ context.Context, _ *meshsession.Client, addr netip.AddrPort) (bool, error) {
			attempts = append(attempts, addr)
			return false, meshsession.ErrDenied
		})
		if !errors.Is(err, meshsession.ErrDenied) || len(attempts) != 1 {
			t.Fatalf("udp=%v retried a port denial: %v %v", udp, attempts, err)
		}
	}
	_, err = dialLANApplication(context.Background(), app, peer, 50052, false, func(context.Context, *meshsession.Client, netip.AddrPort) (bool, error) {
		t.Fatal("agent management port sent through LAN app session")
		return false, nil
	})
	if !errors.Is(err, meshsession.ErrNoRoute) {
		t.Fatal(err)
	}
}
