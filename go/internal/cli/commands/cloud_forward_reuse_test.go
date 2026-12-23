package commands

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// Every connection accepted by `wendy cloud tunnel` asks Cloud for its own
// grant, and they all ask over one authorization connection.
func TestCloudTunnelForwardReusesAuthorizationConnection(t *testing.T) {
	cloud, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	type request struct{ address, method, service string }
	requests := make(chan request, 3)
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		p, _ := peer.FromContext(stream.Context())
		method, _ := grpc.MethodFromServerStream(stream)
		var req pb.RequestTunnelRequest
		if err := stream.RecvMsg(&req); err != nil {
			return err
		}
		requests <- request{p.Addr.String(), method, req.GetRequestBody().GetService()}
		return status.Error(codes.PermissionDenied, "test refusal")
	}))
	go srv.Serve(cloud)
	defer srv.Stop()
	auth := oidcEnrollmentAuth(t)
	tenant, _ := localLiteTestPKI(t)
	auth.Certificates = tenant.Certificates
	auth.CloudGRPC = cloud.Addr().String()
	seedConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})
	id := "00000000-0000-4000-8000-000000000042"
	asset := &cloudpbv2.Asset{Id: id}
	d := cloudDiscoveryDevice{cloudAssetMetadata: asset, v2: asset, key: id}

	ready := make(chan net.Addr, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	failures := make(chan error, 2)
	served := make(chan error, 1)
	go func() {
		served <- cliCloudTransport().Forward(ctx, auth, d.transportAsset(), cloudtransport.ForwardOptions{
			RemotePort: 3000,
			Ready:      func(addr net.Addr) { ready <- addr },
			DialFailed: func(err error) { failures <- err },
		})
	}()

	var listenAddr string
	select {
	case addr := <-ready:
		listenAddr = addr.String()
	case err := <-served:
		t.Fatalf("forwarding failed before listening: %v", err)
	case <-ctx.Done():
		t.Fatal("forwarding did not start")
	}
	var address string
	for i := range 2 {
		local, err := net.Dial("tcp", listenAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer local.Close()
		if i == 0 {
			select {
			case req := <-requests:
				if req.service != "wendy-agent" {
					t.Fatalf("first open probed %q, want the management service", req.service)
				}
				address = req.address
			case <-ctx.Done():
				t.Fatal("first open did not probe agent support")
			}
		}
		select {
		case req := <-requests:
			if req.method != pb.TunnelAuthorizationService_RequestTunnel_FullMethodName || req.service != "tcp-3000" {
				t.Fatalf("unexpected authorization RPC: %s for %s", req.method, req.service)
			}
			if req.address != address {
				t.Fatalf("authorization connection was recreated: %s -> %s", address, req.address)
			}
		case <-ctx.Done():
			t.Fatalf("connection %d did not request fresh authorization", i)
		}
		select {
		case err := <-failures:
			if status.Code(err) != codes.PermissionDenied {
				t.Fatalf("connection %d did not preserve authorization refusal: %v", i, err)
			}
		case <-ctx.Done():
			t.Fatalf("connection %d did not report its refusal", i)
		}
	}
	cancel()
	if err := <-served; err != nil {
		t.Fatalf("forwarding ended with %v", err)
	}
}
