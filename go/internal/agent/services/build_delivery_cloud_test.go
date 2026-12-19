package services

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/interceptor"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshingress"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/testutil/deliverypki"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	relaypb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

// Replace only the broker's byte stream. Exercise the missing route, both
// device TLS handshakes, the operator's real grant store and the image RPCs.
type cloudDeliveryPeers struct {
	*MeshDialer
	outer    *localmesh.Credentials
	listener *meshsession.ApplicationListener
}

func (p cloudDeliveryPeers) DialCloudDelivery(ctx context.Context, device meshid.Device, session string) (net.Conn, error) {
	return meshsession.DialDeliveryTLSWithDialer(ctx, p.outer, device, session,
		func(ctx context.Context, _, _ string) (net.Conn, error) { return p.listener.Dial(ctx) })
}

func newCloudDeliveryPeers(t *testing.T, lab *deliveryRPCLab) cloudDeliveryPeers {
	t.Helper()
	f := lab.f
	identity := func(c deliverypki.Credential) *localmesh.Credentials {
		credentials, err := localmesh.NewCredentials(c.PEM, f.Chain, c.Key)
		if err != nil {
			t.Fatal(err)
		}
		return credentials
	}
	target := identity(f.Target)
	containers := NewContainerService(zap.NewNop(), lab.backend, WithDeliverySource(lab.manager.Get, interceptor.OrgModeStrict))
	admit := NewBuildDeliveryService(lab.manager.Get, lab.backend).CloudAdmission(containers, target, f.Target.PEM, f.Chain, f.Target.Key, zap.NewNop())
	server, err := meshsession.NewServer(target, meshingress.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	listener := meshsession.NewApplicationListener()
	done := make(chan error, 1)
	go func() { done <- server.ServeCloudDeliveryTLS(ctx, listener, admit) }()
	t.Cleanup(func() {
		cancel()
		server.Close()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, net.ErrClosed) {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("delivery listener did not retire")
		}
	})
	d := NewMeshDialer(zap.NewNop(), f.Builder.PEM, f.Builder.Key, f.Chain, nil)
	d.lanLookup = func(context.Context, meshid.Device) (string, bool) { return "", false }
	d.SetLocalServiceDialer(func(context.Context, meshid.Device, uint16) (net.Conn, error) {
		return nil, meshsession.ErrNoRoute
	})
	return cloudDeliveryPeers{d, identity(f.Builder), listener}
}

func (p cloudDeliveryPeers) dialer(t *testing.T, lab *deliveryRPCLab, inner deliverypki.Credential) targetDialer {
	t.Helper()
	client := lab.f.ClientTLS(t, inner)
	return meshTargetDialer(p, func(id string) (DeliveryTarget, error) {
		return DeliveryTarget{Device: lab.f.TargetID, AssetUUID: id}, nil
	}, func(meshid.Device) (*tls.Config, error) { return client, nil }, 50052)
}

func admittedCloudTarget(t *testing.T, lab *deliveryRPCLab) *agentpbv2.PushTarget {
	t.Helper()
	const ref = "lab/app:latest"
	jws := lab.f.Sign(t, lab.f.Claims(ref))
	grant, err := agentpbv2.NewWendyBuildDeliveryServiceClient(lab.operator).AdmitDelivery(t.Context(), &agentpbv2.AdmitDeliveryRequest{AuthorizationJws: jws})
	if err != nil {
		t.Fatal(err)
	}
	return &agentpbv2.PushTarget{
		AssetUuid: lab.f.TargetID.UUID().String(), Repository: ref, RegistryPort: 5000,
		DeliverySession: grant.GetSession(), DeliveryAuthorizationJws: jws,
	}
}

func TestCloudDeliveryWithoutLocalRoute(t *testing.T) {
	lab := newDeliveryRPCLab(t)
	peers := newCloudDeliveryPeers(t, lab)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	target := admittedCloudTarget(t, lab)
	img, _ := deliveryFixture(t)
	ready := make(chan struct{})
	lab.backend.chunksReady = ready
	var remaining atomic.Int32
	remaining.Store(int32(chunkCount(t, testImageLayers())))
	lab.backend.stageChunkFn = func(context.Context, [32]byte, []byte) error {
		if remaining.Add(-1) == 0 {
			close(ready)
		}
		return nil
	}
	svc, stream := deliveryService(t, peers.dialer(t, lab, lab.f.Builder))
	if err := svc.deliverByChunks(ctx, &buildProgress{stream: stream}, 0, img, target, freshResolvedLayers(t)); err != nil {
		t.Fatal(err)
	}
	// Reconnect after publication, exactly as the production builder does.
	if err := svc.confirmDelivery(ctx, target); err != nil {
		t.Fatal(err)
	}
	if remaining.Load() != 0 || lab.backend.preparations.Load() != 1 {
		t.Fatalf("remaining chunks %d, preparations %d", remaining.Load(), lab.backend.preparations.Load())
	}
}

// Exercise the real relay caller and gRPC picker through BuildImage. Only the
// Cloud authorization RPC is intercepted, before it could open a network path.
func TestBuildImageCloudDeliveryAccessHint(t *testing.T) {
	f := deliverypki.New(t)
	identity, err := localmesh.NewCredentials(f.Builder.PEM, f.Chain, f.Builder.Key)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := cloudrelay.DevicePrincipalSigner(f.Builder.PEM, []byte(f.Builder.Key))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, reason string
		code         codes.Code
		hint         bool
	}{
		{"masked target", "target device not found", codes.NotFound, true},
		{"denied", "access denied", codes.PermissionDenied, true},
		{"old Cloud", "unknown service", codes.NotFound, false},
		{"other lookup", "broker not found", codes.NotFound, false},
		{"identity", "invalid credential", codes.Unauthenticated, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invocations := stubBuildctlExport(t)
			var calls atomic.Int32
			client := f.ClientTLS(t, f.Builder)
			cloud, err := grpc.NewClient("passthrough:///test", grpc.WithTransportCredentials(credentials.NewTLS(client)),
				grpc.WithUnaryInterceptor(func(_ context.Context, method string, req, _ any, _ *grpc.ClientConn, _ grpc.UnaryInvoker, _ ...grpc.CallOption) error {
					if method != relaypb.TunnelAuthorizationService_RequestTunnel_FullMethodName || req.(*relaypb.RequestTunnelRequest).GetRequestBody().GetService() != cloudrelay.ApplicationService {
						t.Errorf("unexpected Cloud RPC %s", method)
					}
					calls.Add(1)
					return status.Error(tc.code, tc.reason)
				}))
			if err != nil {
				t.Fatal(err)
			}
			defer cloud.Close()
			d := NewMeshDialer(zap.NewNop(), f.Builder.PEM, f.Builder.Key, f.Chain, nil)
			d.lanLookup = func(context.Context, meshid.Device) (string, bool) { return "", false }
			d.SetCloudEndpoint("test.invalid")
			d.appCloud = &cloudAppClient{credentials: identity, conn: cloud, sign: sign, lifetime: t.Context()}
			resolve := func(id string) (DeliveryTarget, error) { return DeliveryTarget{Device: f.TargetID, AssetUUID: id}, nil }
			svc := chunkDeliveryService(t, meshTargetDialer(d, resolve, func(meshid.Device) (*tls.Config, error) { return client, nil }, DefaultTargetAgentPort))
			svc.resolveTarget = resolve
			spec := buildSpecForAuthTest()
			spec.PushTarget.AssetUuid = f.TargetID.UUID().String()
			spec.PushTarget.DeliverySession = strings.Repeat("A", 43)
			spec.PushTarget.DeliveryAuthorizationJws = "private-test-grant"
			err = svc.BuildImage(&stubBuildStream{spec: spec})
			if status.Code(err) != codes.Unavailable || len(*invocations) != 1 || calls.Load() != 1 {
				t.Fatalf("builds=%d, tunnel requests=%d, error=%v", len(*invocations), calls.Load(), err)
			}
			message := err.Error()
			if strings.Contains(message, "illegal status") || strings.Contains(message, spec.PushTarget.DeliveryAuthorizationJws) || strings.Contains(message, spec.PushTarget.DeliverySession) {
				t.Fatal("delivery error included a picker failure or private grant data")
			}
			preview := message[:min(len(message), 500)]
			if !strings.Contains(preview, "Cloud build delivery failed: ") || strings.Contains(preview, "tunnel:request") != tc.hint ||
				(tc.hint && !strings.Contains(preview, "build host has tunnel:request on the target device")) {
				t.Fatalf("unexpected delivery hint in %q", preview)
			}
		})
	}
}

func TestCloudDeliveryIsBoundToOneBuilderAndSession(t *testing.T) {
	lab := newDeliveryRPCLab(t)
	peers := newCloudDeliveryPeers(t, lab)
	f := lab.f
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	target := admittedCloudTarget(t, lab)
	session := target.GetDeliverySession()
	other := lab.admit(t, f.Claims("lab/other:latest"))
	if _, err := peers.DialCloudDelivery(ctx, f.TargetID, strings.Repeat("A", 43)); !errors.Is(err, meshsession.ErrDenied) {
		t.Fatalf("unadmitted session: %v", err)
	}
	wrong := peers
	var err error
	wrong.outer, err = localmesh.NewCredentials(f.OtherBuilder.PEM, f.Chain, f.OtherBuilder.Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.DialCloudDelivery(ctx, f.TargetID, session); !errors.Is(err, meshsession.ErrDenied) {
		t.Fatalf("wrong outer key: %v", err)
	}
	for _, inner := range []deliverypki.Credential{f.Operator, f.OtherBuilder, f.Builder} {
		conn, err := peers.dialer(t, lab, inner)(ctx, target)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		images := agentpb.NewWendyContainerServiceClient(conn)
		receipts := agentpbv2.NewWendyBuildDeliveryServiceClient(conn)
		id := session
		if inner.Leaf.Equal(f.Builder.Leaf) {
			id = other // a different valid session for the very same builder
		}
		bound, stop := context.WithTimeout(grantContext(id), 3*time.Second)
		defer stop()
		if _, err := images.QueryChunks(bound, &agentpb.QueryChunksRequest{}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("wrong inner caller or session reached chunk service: %v", err)
		}
		if _, err := receipts.GetDeliveryStatus(ctx, &agentpbv2.GetDeliveryStatusRequest{Session: id}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("wrong inner caller or session read receipt: %v", err)
		}
		if _, err := receipts.GetDeliveryCapabilities(ctx, &agentpbv2.GetDeliveryCapabilitiesRequest{}); status.Code(err) != codes.Unimplemented {
			t.Fatalf("non-delivery RPC on delivery stream: %v", err)
		}
		if _, err := images.StopContainer(ctx, &agentpb.StopContainerRequest{AppName: "unrelated"}); status.Code(err) != codes.Unimplemented && status.Code(err) != codes.PermissionDenied {
			t.Fatalf("app control on delivery stream: %v", err)
		}
	}
	if lab.backend.queries.Load() != 0 {
		t.Fatal("unauthorized request reached backend")
	}
}
