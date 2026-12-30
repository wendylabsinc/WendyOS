package main

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/meshpeer"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *topologyRPC) WatchFullLocalMeshTopology(_ *pb.WatchFullLocalMeshTopologyRequest, stream grpc.ServerStreamingServer[pb.TopologyFrame]) error {
	r, err := s.viewer(stream.Context())
	if err != nil {
		return err
	}
	ctx, cancel := r.watchLifetime(stream.Context())
	defer cancel()
	return r.graph.Watch(ctx, stream.Send)
}

func (s *topologyRPC) WatchGraph(req *pb.CollectorRequest, stream grpc.ServerStreamingServer[pb.TopologyFrame]) error {
	r, d, err := s.device(stream.Context())
	if err != nil {
		return err
	}
	ctx, cancel := r.watchLifetime(stream.Context())
	defer cancel()
	return s.peerGraph(ctx, r, d, req, stream.Send)
}

func (s *topologyRPC) WatchDirectLinks(req *pb.ReporterRequest, stream grpc.ServerStreamingServer[pb.TopologyFrame]) error {
	r, d, err := s.device(stream.Context())
	if err != nil {
		return err
	}
	ctx, cancel := r.watchLifetime(stream.Context())
	defer cancel()
	return r.graph.WatchDirectLinks(ctx, d, req, stream.Send)
}

// One physical connection per active upstream watch. Cancelling the last
// consumer also retires the transport and its ordered reference table.
func (r *roleRuntime) WatchGraph(ctx context.Context, d meshid.Device, req *pb.CollectorRequest, send func(*pb.TopologyFrame) error) error {
	cc, err := r.dial(d)
	if err != nil {
		return err
	}
	defer cc.Close()
	stream, err := pb.NewWendyTopologyCollectorServiceClient(cc).WatchGraph(ctx, req)
	if err != nil {
		return err
	}
	return receiveTopology(stream, send)
}

func (r *roleRuntime) WatchDirectLinks(ctx context.Context, d meshid.Device, req *pb.ReporterRequest, send func(*pb.TopologyFrame) error) error {
	if r.lite(d) {
		return meshpeer.WatchLiteDirectLinks(ctx, r.node, d, req, send)
	}
	cc, err := r.dial(d)
	if err != nil {
		return err
	}
	defer cc.Close()
	stream, err := pb.NewWendyTopologyReporterServiceClient(cc).WatchDirectLinks(ctx, req)
	if err != nil {
		return err
	}
	return receiveTopology(stream, send)
}

func receiveTopology(stream grpc.ServerStreamingClient[pb.TopologyFrame], send func(*pb.TopologyFrame) error) error {
	for {
		f, err := stream.Recv()
		if err != nil {
			return err
		}
		if err := send(f); err != nil {
			return err
		}
	}
}

// Called only after viewer or device has validated the TLS identity. Bind
// long-lived demand to the credential that established the stream.
func (r *roleRuntime) watchLifetime(ctx context.Context) (context.Context, context.CancelFunc) {
	leaf := rolePeerLeaf(ctx)
	if leaf == nil {
		closed, cancel := context.WithCancel(ctx)
		cancel()
		return closed, cancel
	}
	return context.WithDeadline(ctx, r.peerDeadline(leaf))
}

// A private consumer must remain a reachable member of this mesh. The
// reporter path performs its own holder check on every poll.
func (s *roleService) peerGraph(parent context.Context, r *roleRuntime, d meshid.Device, req *pb.CollectorRequest, send func(*pb.TopologyFrame) error) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	admitted := func() bool {
		active, _, err := s.admit(d)
		return err == nil && active == r
	}
	go func() {
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if !admitted() {
					cancel()
					return
				}
			}
		}
	}()
	return r.graph.WatchGraph(ctx, req, func(f *pb.TopologyFrame) error {
		if !admitted() {
			return status.Error(codes.PermissionDenied, "mesh membership changed")
		}
		return send(f)
	})
}
