package operatormesh

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperatorlink"
	"google.golang.org/grpc"
)

// WaitForStartup publishes a reachable peer as soon as it can serve requests.
// A usable local carrier can also start discovery before all sources finish.
func (s *Session) WaitForStartup(ctx context.Context) error {
	s.runMu.Lock()
	started, done, scanned := s.started, s.runDone, s.initialScanDone
	s.runMu.Unlock()
	if !started {
		return io.ErrClosedPipe
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		status := s.CarrierStatus()
		if s.hasPeerRoute() || (scanned == nil && !s.pendingCandidates) || len(status.OperatorCarriers) > 0 {
			// Live status will take over from the pre-publication record.
			if report := s.options.ReportStartup; report != nil {
				report(grpcclient.OperatorCarrierStatus{})
			}
			return nil
		}
		if report := s.options.ReportStartup; report != nil {
			report(status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return io.ErrClosedPipe
		case <-scanned:
			scanned = nil
		case <-tick.C:
		}
	}
}

func (s *Session) hasPeerRoute() bool {
	if peer, ok := s.AdjacentPeer(); ok {
		snapshot := s.Snapshot()
		for _, manifest := range snapshot.Devices {
			owner, err := manifest.Peer(peer.Tenant())
			if err != nil || owner != peer || manifest.Withdraw || clockskew.Passed(time.UnixMilli(manifest.Expires), time.Now()) || manifest.Route == nil || !snapshot.RouteAuthorizations[*manifest.Route] {
				continue
			}
			for _, route := range snapshot.ForwardingRoutes {
				if !route.Unreachable && !route.Local && route.Prefix == manifest.Route.Prefix && route.RouterID == manifest.Route.RouterID && route.Seqno == manifest.Route.Seqno {
					return true
				}
			}
		}
	}
	return false
}

// AgentConnection reuses the actual adjacent router's pinned operator TLS
// attachment. Run must already be draining its packets and controls. The
// session retains one normal HTTP/2 client, reusable by concurrent RPC calls;
// closing that client releases it, and closing the session closes it as well.
// This does not dial a different device through an adjacent router's identity.
func (s *Session) AgentConnection(ctx context.Context) (*grpcclient.AgentConnection, error) {
	s.runMu.Lock()
	started, done := s.started, s.runDone
	s.runMu.Unlock()
	if !started {
		return nil, io.ErrClosedPipe
	}
	for {
		if peer, ok := s.AdjacentPeer(); ok {
			return s.AgentConnectionForPeer(ctx, peer)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
			return nil, io.ErrClosedPipe
		case <-s.linkChanged:
		}
	}

}

func (s *Session) AgentConnectionForPeer(ctx context.Context, peer meshid.Device) (*grpcclient.AgentConnection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.closed || !s.started {
		return nil, io.ErrClosedPipe
	}
	// Keep carrier removal serialized with client publication, so a client
	// cannot be inserted just after its last carrier has retired.
	s.linkMu.RLock()
	defer s.linkMu.RUnlock()
	if !s.hasDirectPeerLocked(peer) {
		return nil, io.ErrClosedPipe
	}
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	if found := s.agentClients[peer]; found != nil {
		return found, nil
	}
	conn, err := grpc.NewClient("passthrough:///operator-agent", grpc.WithIdleTimeout(0), grpc.WithTransportCredentials(meshoperatorlink.AgentTransportCredentials(nil)), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return s.openAgentForPeer(ctx, peer) }))
	if err != nil {
		return nil, err
	}
	result := grpcclient.NewFromConn(conn)
	result.Host = peer.Principal()
	result.IsMTLS = true
	info := s.certificate
	result.CertInfo = &info
	result.AddCloser(agentClientRelease(func() {
		s.agentMu.Lock()
		if s.agentClients[peer] == result {
			delete(s.agentClients, peer)
		}
		s.agentMu.Unlock()
	}))
	s.agentClients[peer] = result
	return result, nil
}

type agentClientRelease func()

func (f agentClientRelease) Close() error { f(); return nil }

func (s *Session) openAgent(ctx context.Context, _ string) (net.Conn, error) {
	peer, ok := s.AdjacentPeer()
	if !ok {
		return nil, io.ErrClosedPipe
	}
	return s.openAgentForPeer(ctx, peer)
}
