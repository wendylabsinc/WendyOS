package main

import (
	"context"
	"crypto/x509"
	"errors"
	"log"
	"net"
	"sync/atomic"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshpeer"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshroles"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/agent/topology"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	rolespb "github.com/wendylabsinc/wendy/go/proto/gen/meshrolespb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// The RPC listeners outlive individual mesh configurations. Scope every worker
// and dial to the node that supplied its credentials and signed directory.
type roleService struct {
	rolespb.UnimplementedWendyLeadershipServiceServer
	current atomic.Pointer[roleRuntime]
}

type roleRuntime struct {
	ctx     context.Context
	node    *localmesh.Node
	manager *meshroles.Manager
	graph   *topology.Engine
}

func (s *roleService) register(srv *grpc.Server) {
	rolespb.RegisterWendyLeadershipServiceServer(srv, s)
	s.registerTopology(srv)
}

func (s *roleService) start(parent context.Context, node *localmesh.Node) func() {
	ctx, cancel := context.WithCancel(parent)
	r := &roleRuntime{ctx: ctx, node: node}
	r.manager = meshroles.New(meshroles.Config{Self: node.Credentials.Device, Snapshot: node.Snapshot, Publish: node.ReplaceRoles, Probe: r.probe})
	done := make(chan struct{})
	if err := r.startTopology(); err != nil {
		log.Printf("Wendy Net topology registration failed: %v", err)
		cancel()
		return func() {}
	}
	s.current.Store(r)
	go func() { defer close(done); r.manager.Run(ctx) }()
	return func() { s.current.CompareAndSwap(r, nil); cancel(); <-done }
}

func (s *roleService) runtime() (*roleRuntime, error) {
	r := s.current.Load()
	if r == nil || r.ctx.Err() != nil {
		return nil, status.Error(codes.Unavailable, "Wendy Net is inactive")
	}
	return r, nil
}

// The mTLS interceptor verifies the chain at handshake. An HTTP/2 connection
// can outlive that credential, so check its lifetime again for each RPC.
func rolePeerLeaf(ctx context.Context) *x509.Certificate {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || !info.State.HandshakeComplete || len(info.State.PeerCertificates) == 0 {
		return nil
	}
	return info.State.PeerCertificates[0]
}

func (r *roleRuntime) peerDeadline(leaf *x509.Certificate) time.Time {
	policy := r.node.Credentials.CertificateTimePolicy()
	wall := policy.WallTime()
	return leaf.NotAfter.Add(wall.Sub(policy.BaseTime(wall)))
}

func (s *roleService) device(ctx context.Context) (*roleRuntime, meshid.Device, error) {
	leaf := rolePeerLeaf(ctx)
	if leaf != nil {
		if d, err := meshid.DeviceFromCert(leaf); err == nil {
			r, d, err := s.admit(d)
			if err != nil {
				return nil, meshid.Device{}, err
			}
			if time.Now().Before(r.peerDeadline(leaf)) {
				return r, d, nil
			}
		}
	}
	return nil, meshid.Device{}, status.Error(codes.PermissionDenied, "authenticated device required")
}

// The device identity here comes only from a verified transport. Never admit
// cloud-only neighbours or operator routers to private device methods.
func (s *roleService) admit(d meshid.Device) (*roleRuntime, meshid.Device, error) {
	r, err := s.runtime()
	if err != nil {
		return nil, meshid.Device{}, err
	}
	self := r.node.Credentials.Device
	if d.IsValid() && !d.IsOperator() && d != self && d.Tenant() == self.Tenant() {
		if _, ok := meshroles.Reachable(r.node.Snapshot(), time.Now())[d]; ok {
			return r, d, nil
		}
	}
	return nil, meshid.Device{}, status.Error(codes.PermissionDenied, "reachable tenant device required")
}

func (r *roleRuntime) confirm(req *rolespb.ConfirmRoleRequest) (*rolespb.ConfirmRoleResponse, error) {
	if !localmesh.ValidRole(req.GetRole()) || req.GetRun() == 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid role or run")
	}
	ready, established := r.manager.Confirm(req.Role, req.Run)
	return &rolespb.ConfirmRoleResponse{Ready: ready, Established: established}, nil
}

func (s *roleService) ConfirmRole(ctx context.Context, req *rolespb.ConfirmRoleRequest) (*rolespb.ConfirmRoleResponse, error) {
	r, _, err := s.device(ctx)
	if err != nil {
		return nil, err
	}
	return r.confirm(req)
}

func (s *roleService) liteServer() meshpeer.LiteServer {
	return meshpeer.LiteServer{Graph: s.liteGraph, Confirm: func(_ context.Context, d meshid.Device, req *rolespb.ConfirmRoleRequest) (*rolespb.ConfirmRoleResponse, error) {
		r, _, err := s.admit(d)
		if err != nil {
			return nil, err
		}
		return r.confirm(req)
	}}
}

func (r *roleRuntime) lite(d meshid.Device) bool {
	m, ok := meshroles.Reachable(r.node.Snapshot(), time.Now())[d]
	return ok && m.Platform == localmesh.PlatformLite
}

func (r *roleRuntime) probe(ctx context.Context, d meshid.Device, role string, run uint64) (bool, bool, error) {
	if r.lite(d) {
		return meshpeer.ConfirmLite(ctx, r.node, d, role, run)
	}
	cc, err := r.dial(d)
	if err != nil {
		return false, false, err
	}
	defer cc.Close()
	answer, err := rolespb.NewWendyLeadershipServiceClient(cc).ConfirmRole(ctx, &rolespb.ConfirmRoleRequest{Role: role, Run: run})
	if err != nil {
		return false, false, err
	}
	return answer.Ready, answer.Established, nil
}

// Dial the signed native agent endpoint over the mesh only. Recheck the
// installed route at each connect, and pin the entire tenant/device principal.
func (r *roleRuntime) dial(d meshid.Device) (*grpc.ClientConn, error) {
	if !d.IsValid() || d.IsOperator() {
		return nil, errors.New("expected a device")
	}
	cfg, err := r.node.Credentials.PeerTLSWithTickets(d, "h2", "mesh-role-grpc")
	if err != nil {
		return nil, err
	}
	return grpc.NewClient("passthrough:///"+d.MeshAddress().String(), grpc.WithTransportCredentials(credentials.NewTLS(cfg)), grpc.WithDisableRetry(), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		snap := r.node.Snapshot()
		m, ok := meshroles.Reachable(snap, time.Now())[d]
		if !ok || m.AgentPort == 0 || m.Platform != localmesh.PlatformWendyOS {
			return nil, meshsession.ErrNoRoute
		}
		addr, native, err := meshsession.ResolveAgentMTLS(snap, d, m.AgentPort)
		if err != nil {
			return nil, err
		}
		if !native {
			return nil, meshsession.ErrUnsupportedTransport
		}
		return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp6", addr.String())
	}))
}
