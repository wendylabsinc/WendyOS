package main

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshpeer"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshroles"
	"github.com/wendylabsinc/wendy/go/internal/agent/topology"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	agent "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type topologyRPC struct {
	agent.UnimplementedWendyMeshTopologyServiceServer
	pb.UnimplementedWendyTopologyCollectorServiceServer
	pb.UnimplementedWendyTopologyReporterServiceServer
	*roleService
}

func (s *roleService) registerTopology(srv *grpc.Server) {
	api := &topologyRPC{roleService: s}
	agent.RegisterWendyMeshTopologyServiceServer(srv, api)
	pb.RegisterWendyTopologyCollectorServiceServer(srv, api)
	pb.RegisterWendyTopologyReporterServiceServer(srv, api)
}

func (r *roleRuntime) startTopology() error {
	r.graph = topology.New(r.ctx, topology.Config{Self: r.node.Credentials.Device, Snapshot: r.node.Snapshot, Roles: r.manager, Peer: r})
	_, err := r.manager.Register(topology.Role, meshroles.Handler{
		Accept: func(m localmesh.Manifest) bool {
			return m.Platform == localmesh.PlatformWendyOS && m.AgentTransport == localmesh.AgentMTLS
		},
		Stop: r.graph.StopRun,
	})
	return err
}

// A viewer can be completely outside the mesh. Its principal must still
// belong to the active tenant, independently of the listener's grace policy.
func (s *topologyRPC) viewer(ctx context.Context) (*roleRuntime, error) {
	r, err := s.runtime()
	if err != nil {
		return nil, err
	}
	if leaf := rolePeerLeaf(ctx); leaf != nil && time.Now().Before(r.peerDeadline(leaf)) {
		if id, found, err := certs.IdentityFromCert(leaf); err == nil && found && id.TenantUUID == r.node.Credentials.Device.Tenant().String() {
			if id.EntityType == certs.EntityUser {
				return r, nil
			}
			if _, err := meshid.DeviceFromCert(leaf); err == nil {
				return r, nil
			}
		}
	}
	return nil, status.Error(codes.PermissionDenied, "tenant viewer required")
}

func (s *topologyRPC) GetFullLocalMeshTopology(ctx context.Context, _ *pb.GetFullLocalMeshTopologyRequest) (*pb.TopologyFrame, error) {
	r, err := s.viewer(ctx)
	if err != nil {
		return nil, err
	}
	frame, err := r.graph.Get(ctx)
	if err != nil {
		return nil, err
	}
	// A slow collection can outlive a credential or node configuration.
	active, err := s.viewer(ctx)
	if err != nil {
		return nil, err
	}
	if active != r {
		return nil, status.Error(codes.Unavailable, "mesh runtime changed")
	}
	return frame, nil
}

func (s *topologyRPC) GetGraph(ctx context.Context, req *pb.CollectorRequest) (*pb.TopologyFrame, error) {
	r, d, err := s.device(ctx)
	if err != nil {
		return nil, err
	}
	return s.readPeerGraph(ctx, r, d, req)
}

func (s *roleService) readPeerGraph(ctx context.Context, r *roleRuntime, d meshid.Device, req *pb.CollectorRequest) (*pb.TopologyFrame, error) {
	frame, err := r.graph.GetGraph(ctx, req)
	if err != nil {
		return nil, err
	}
	active, _, err := s.admit(d)
	if err != nil {
		return nil, err
	}
	if active != r {
		return nil, status.Error(codes.Unavailable, "mesh runtime changed")
	}
	return frame, nil
}

func (s *topologyRPC) GetDirectLinks(ctx context.Context, req *pb.ReporterRequest) (*pb.TopologyFrame, error) {
	r, peer, err := s.device(ctx)
	if err != nil {
		return nil, err
	}
	return r.graph.GetDirectLinks(ctx, peer, req)
}

func (s *roleService) liteGraph(ctx context.Context, d meshid.Device, req *pb.CollectorRequest, watch bool, send func(*pb.TopologyFrame) error) error {
	r, _, err := s.admit(d)
	if err != nil {
		return err
	}
	if !req.GetIncludeDirectory() {
		return status.Error(codes.InvalidArgument, "Lite entry requires a self-contained graph")
	}
	if watch {
		return status.Error(codes.Unimplemented, "topology watch unavailable")
	}
	frame, err := s.readPeerGraph(ctx, r, d, req)
	if err != nil {
		return err
	}
	return send(frame)
}

func (r *roleRuntime) GetGraph(ctx context.Context, d meshid.Device, req *pb.CollectorRequest) (*pb.TopologyFrame, error) {
	cc, err := r.dial(d)
	if err != nil {
		return nil, err
	}
	defer cc.Close()
	return pb.NewWendyTopologyCollectorServiceClient(cc).GetGraph(ctx, req)
}

func (r *roleRuntime) GetDirectLinks(ctx context.Context, d meshid.Device, req *pb.ReporterRequest) (*pb.TopologyFrame, error) {
	if r.lite(d) {
		return meshpeer.GetLiteDirectLinks(ctx, r.node, d, req)
	}
	cc, err := r.dial(d)
	if err != nil {
		return nil, err
	}
	defer cc.Close()
	return pb.NewWendyTopologyReporterServiceClient(cc).GetDirectLinks(ctx, req)
}
