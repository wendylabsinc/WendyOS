package cloudtransport

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func TestForwardRejectsInvalidSelectionBeforeListening(t *testing.T) {
	asset := Asset{V2: &cloudpbv2.Asset{Id: "00000000-0000-4000-8000-000000000001"}}
	login := &config.AuthConfig{Certificates: []config.CertificateInfo{{}}}
	for _, opts := range []ForwardOptions{
		{LocalPort: 65536, RemotePort: 80}, {RemotePort: 65536, UDP: true}, {RemotePort: 0},
		{RemotePort: 80, BrokerURL: "https://broker.invalid"},
	} {
		opts.Ready = func(net.Addr) { t.Fatal("opened a listener for an invalid request") }
		if err := (Client{}).Forward(t.Context(), login, asset, opts); err == nil {
			t.Fatal("accepted invalid forwarding options")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := (Client{}).Forward(ctx, login, asset, ForwardOptions{RemotePort: 80}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled forward: %v", err)
	}
}

func TestForwardAllocatesLoopbackPortAndReleasesItOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	asset := Asset{V2: &cloudpbv2.Asset{Id: "00000000-0000-4000-8000-000000000001"}}
	login := &config.AuthConfig{Certificates: []config.CertificateInfo{{}}}
	var address string
	err := (Client{}).Forward(ctx, login, asset, ForwardOptions{RemotePort: agentTLSPort, Ready: func(addr net.Addr) {
		local := addr.(*net.TCPAddr)
		if !local.IP.IsLoopback() || local.Port == 0 {
			t.Fatalf("invalid local address: %v", addr)
		}
		address = addr.String()
		cancel()
	}})
	if err != nil {
		t.Fatal(err)
	}
	if address == "" {
		t.Fatal("did not publish listener")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()
}
