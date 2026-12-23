package services

import (
	"context"
	"crypto/x509"
	"net"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/delivery"
	"github.com/wendylabsinc/wendy/go/internal/agent/interceptor"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/agent/mtls"
	"github.com/wendylabsinc/wendy/go/internal/shared/builddelivery"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperatorlink"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// CloudAdmission opens one in-memory image receiver for an already admitted
// operator grant. No agent, registry or application TCP port is forwarded.
// The outer app session authenticates the builder before we allocate a server;
// the inner mTLS connection retains the build host's normal target pin.
func (s *BuildDeliveryService) CloudAdmission(containers *ContainerService, identity *localmesh.Credentials, certPEM, chainPEM, keyPEM string, logger *zap.Logger) meshsession.DeliveryAdmission {
	return func(ctx context.Context, builder *x509.Certificate, session string) (net.Conn, error) {
		snapshot, err := s.snapshot()
		if err != nil || snapshot.Target != identity.Device {
			return nil, meshsession.ErrDenied
		}
		// Policy also admits a completed job so a reconnect can check its receipt.
		claims, err := snapshot.Store.Policy(session, builder)
		if err != nil {
			return nil, meshsession.ErrDenied
		}
		server, err := mtls.NewMeshServer(certPEM, chainPEM, keyPEM, logger,
			identity.CertificateTimePolicy(), snapshot.Scope, interceptor.OrgModeStrict, identity.ConfigureTLSServer,
			grpc.ChainUnaryInterceptor(interceptor.UnaryErrorInterceptor(logger)),
			grpc.ChainStreamInterceptor(interceptor.StreamErrorInterceptor(logger)))
		if err != nil {
			return nil, err
		}
		app := &deliveryApplication{builder: builder, session: session, status: s, containers: containers}
		agentpbv2.RegisterWendyBuildDeliveryServiceServer(server, app)
		agentpb.RegisterWendyContainerServiceServer(server, app)

		// The outer session owns the pipe. Its cancellation, enrollment retirement
		// or grant expiry must also release a blocked inner TLS handshake.
		listener := meshoperatorlink.NewMeshTLSListener()
		lifetime, cancel := context.WithDeadline(ctx, time.Unix(claims.ValidUntil, 0))
		context.AfterFunc(lifetime, server.Stop)
		go func() {
			defer cancel()
			_ = server.Serve(listener)
		}()
		conn, err := listener.DialContext(lifetime)
		if err != nil {
			cancel()
			return nil, err
		}
		return conn, nil
	}
}

// Only the five delivery operations have implementations here. The underlying
// handlers recheck the grant and enforce expiry, quota and publication scope.
type deliveryApplication struct {
	agentpb.UnimplementedWendyContainerServiceServer
	agentpbv2.UnimplementedWendyBuildDeliveryServiceServer
	builder    *x509.Certificate
	session    string
	status     *BuildDeliveryService
	containers *ContainerService
}

func (a *deliveryApplication) check(ctx context.Context) error {
	sessions := metadata.ValueFromIncomingContext(ctx, builddelivery.MetadataKey)
	if !a.builder.Equal(delivery.Leaf(ctx)) || len(sessions) != 1 || sessions[0] != a.session {
		return status.Error(codes.PermissionDenied, "builder or session differs from the admitted delivery")
	}
	return nil
}

func (a *deliveryApplication) GetDeliveryStatus(ctx context.Context, req *agentpbv2.GetDeliveryStatusRequest) (*agentpbv2.GetDeliveryStatusResponse, error) {
	// Final confirmation can arrive on a fresh connection without metadata.
	if !a.builder.Equal(delivery.Leaf(ctx)) || req.GetSession() != a.session {
		return nil, status.Error(codes.PermissionDenied, "builder or session differs from the admitted delivery")
	}
	return a.status.GetDeliveryStatus(ctx, req)
}

func (a *deliveryApplication) QueryChunks(ctx context.Context, req *agentpb.QueryChunksRequest) (*agentpb.QueryChunksResponse, error) {
	if err := a.check(ctx); err != nil {
		return nil, err
	}
	return a.containers.QueryChunks(ctx, req)
}

func (a *deliveryApplication) QueryLayers(ctx context.Context, req *agentpb.QueryLayersRequest) (*agentpb.QueryLayersResponse, error) {
	if err := a.check(ctx); err != nil {
		return nil, err
	}
	return a.containers.QueryLayers(ctx, req)
}

func (a *deliveryApplication) WriteChunks(stream grpc.ClientStreamingServer[agentpb.WriteChunksRequest, agentpb.WriteChunksResponse]) error {
	if err := a.check(stream.Context()); err != nil {
		return err
	}
	return a.containers.WriteChunks(stream)
}

func (a *deliveryApplication) PrepareImage(ctx context.Context, req *agentpb.RunContainerLayersRequest) (*agentpb.PrepareImageResponse, error) {
	if err := a.check(ctx); err != nil {
		return nil, err
	}
	return a.containers.PrepareImage(ctx, req)
}
