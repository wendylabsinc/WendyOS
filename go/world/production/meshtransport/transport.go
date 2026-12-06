// Package meshtransport hosts simulator World replicas on the genuine Wendy Net
// router and private IPv6 stack. It creates no enrollment or hardware authority.
// Callers provide already commissioned credentials, peer policy and World auth.
package meshtransport

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/cli/netmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	replicav1 "github.com/wendylabsinc/wendy/go/world/production/api/world/replica/v1"
	"github.com/wendylabsinc/wendy/go/world/production/replication"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

const AgentPort uint16 = 50052

type Config struct {
	Directory    string
	Credentials  *localmesh.Credentials
	Peer         meshid.Device
	Service      replicav1.WorldReplicaServiceServer
	Authenticate func(context.Context, [][]byte) (replication.Identity, error)
	Current      func() bool
	Invalidated  <-chan struct{}
}

type Host struct {
	Node    *localmesh.Node
	Network *netmesh.Network
	cfg     Config
	ctx     context.Context
	cancel  context.CancelFunc
	server  *grpc.Server
	done    chan struct{}
	once    sync.Once
}

func New(ctx context.Context, cfg Config) (*Host, error) {
	if ctx == nil || cfg.Credentials == nil || cfg.Service == nil || cfg.Authenticate == nil || cfg.Current == nil || cfg.Invalidated == nil || !cfg.Current() || !cfg.Peer.IsValid() || cfg.Peer == cfg.Credentials.Device || cfg.Peer.Tenant() != cfg.Credentials.Device.Tenant() {
		return nil, replication.ErrDenied
	}
	if err := os.MkdirAll(cfg.Directory, 0700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	network, err := netmesh.NewNetwork(cfg.Credentials.Device)
	if err != nil {
		cancel()
		return nil, err
	}
	node, err := localmesh.NewNodeWithNetwork(ctx, cfg.Directory, cfg.Credentials, "world replica simulation", AgentPort, network)
	if err != nil {
		cancel()
		network.Close()
		return nil, err
	}
	listener, err := network.ListenTCP(AgentPort)
	if err != nil {
		cancel()
		network.Close()
		return nil, err
	}
	tlsConfig, err := cfg.Credentials.PeerTLS(cfg.Peer)
	if err != nil {
		cancel()
		listener.Close()
		network.Close()
		return nil, err
	}
	tlsConfig.MinVersion = tls.VersionTLS13
	tlsConfig.NextProtos = []string{"h2"}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsConfig)), grpc.MaxRecvMsgSize(replication.MaxPageBytes), grpc.MaxSendMsgSize(replication.MaxPageBytes))
	replicav1.RegisterWorldReplicaServiceServer(server, cfg.Service)
	h := &Host{Node: node, Network: network, cfg: cfg, ctx: ctx, cancel: cancel, server: server, done: make(chan struct{})}
	go func() { defer close(h.done); _ = node.Run(); cancel() }()
	go func() { _ = server.Serve(listener); cancel() }()
	go func() {
		select {
		case <-cfg.Invalidated:
			cancel()
		case <-ctx.Done():
		}
		server.Stop()
	}()
	return h, nil
}
func (h *Host) Close() error { h.once.Do(func() { h.cancel(); h.server.Stop(); <-h.done }); return nil }

func (h *Host) IncomingPeer(ctx context.Context) (replication.Identity, error) {
	if !h.cfg.Current() || h.ctx.Err() != nil {
		return replication.Identity{}, replication.ErrDenied
	}
	p, ok := peer.FromContext(ctx)
	if !ok {
		return replication.Identity{}, replication.ErrDenied
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || info.State.Version < tls.VersionTLS13 {
		return replication.Identity{}, replication.ErrDenied
	}
	var chain [][]byte
	for _, cert := range info.State.PeerCertificates {
		chain = append(chain, cert.Raw)
	}
	id, err := h.cfg.Authenticate(ctx, chain)
	if err != nil || id.Device != h.cfg.Peer.Principal() {
		return replication.Identity{}, replication.ErrDenied
	}
	return id, nil
}

func (h *Host) Dial(ctx context.Context, principal string) (replication.Connection, error) {
	if principal != h.cfg.Peer.Principal() || !h.cfg.Current() || h.ctx.Err() != nil {
		return replication.Connection{}, replication.ErrDenied
	}
	cfg, err := h.cfg.Credentials.PeerTLS(h.cfg.Peer)
	if err != nil {
		return replication.Connection{}, err
	}
	cfg.MinVersion = tls.VersionTLS13
	cfg.NextProtos = []string{"h2"}
	cfg.ClientSessionCache = nil
	var mu sync.Mutex
	var authenticated replication.Identity
	original := cfg.VerifyConnection
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		if h.ctx.Err() != nil || !h.cfg.Current() {
			return replication.ErrDenied
		}
		if original != nil {
			if err := original(state); err != nil {
				return err
			}
		}
		var chain [][]byte
		for _, cert := range state.PeerCertificates {
			chain = append(chain, cert.Raw)
		}
		authCtx, cancel := context.WithTimeout(h.ctx, 2*time.Second)
		defer cancel()
		id, err := h.cfg.Authenticate(authCtx, chain)
		if err != nil || id.Device != principal {
			return replication.ErrDenied
		}
		mu.Lock()
		defer mu.Unlock()
		if authenticated.Device != "" && authenticated != id {
			return replication.ErrDenied
		}
		authenticated = id
		return nil
	}
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(h.ctx, cancel)
	defer stop()
	conn, err := grpc.DialContext(dialCtx, "passthrough:///wendy-world-replica", grpc.WithBlock(), grpc.WithTransportCredentials(credentials.NewTLS(cfg)), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		if !h.cfg.Current() {
			return nil, replication.ErrDenied
		}
		if _, native, err := meshsession.ResolveAgentMTLS(h.Node.Snapshot(), h.cfg.Peer, AgentPort); err != nil || !native {
			return nil, replication.ErrDenied
		}
		raw, err := h.Network.DialContext(ctx, netip.AddrPortFrom(h.cfg.Peer.MeshAddress(), AgentPort).String())
		if err != nil {
			return nil, err
		}
		if _, native, err := meshsession.ResolveAgentMTLS(h.Node.Snapshot(), h.cfg.Peer, AgentPort); err != nil || !native || !h.cfg.Current() {
			raw.Close()
			return nil, replication.ErrDenied
		}
		return raw, nil
	}), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(replication.MaxPageBytes), grpc.MaxCallSendMsgSize(replication.MaxPageBytes)))
	if err != nil {
		return replication.Connection{}, err
	}
	mu.Lock()
	id := authenticated
	mu.Unlock()
	if id.Device != principal {
		conn.Close()
		return replication.Connection{}, replication.ErrDenied
	}
	return replication.Connection{Identity: id, Client: replicav1.NewWorldReplicaServiceClient(conn), Close: conn}, nil
}

// ConnectLoopback attaches two commissioned routers over actual localhost TCP
// with native mutually authenticated TLS. Cancel removes only this carrier;
// signed World records retain their original freshness and ordering bounds.
func ConnectLoopback(ctx context.Context, a, b *Host) (context.CancelFunc, error) {
	if a == nil || b == nil || a.cfg.Peer != b.cfg.Credentials.Device || b.cfg.Peer != a.cfg.Credentials.Device {
		return nil, replication.ErrDenied
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	linkCtx, cancel := context.WithCancel(ctx)
	serverTLS, err := b.cfg.Credentials.PeerTLS(a.cfg.Credentials.Device)
	if err != nil {
		listener.Close()
		cancel()
		return nil, err
	}
	clientTLS, err := a.cfg.Credentials.PeerTLS(b.cfg.Credentials.Device)
	if err != nil {
		listener.Close()
		cancel()
		return nil, err
	}
	serverTLS.NextProtos = []string{localmesh.StreamALPN}
	clientTLS.NextProtos = []string{localmesh.StreamALPN}
	results := make(chan error, 2)
	attach := func(host *Host, remote meshid.Device, conn *tls.Conn) {
		defer conn.Close()
		stop := context.AfterFunc(linkCtx, func() { conn.Close() })
		defer stop()
		err := conn.HandshakeContext(linkCtx)
		results <- err
		if err == nil {
			_ = host.Node.AttachStream(linkCtx, remote, conn, 256)
		}
	}
	go func() {
		defer listener.Close()
		raw, err := listener.Accept()
		if err != nil {
			results <- err
			return
		}
		attach(b, a.cfg.Credentials.Device, tls.Server(raw, serverTLS))
	}()
	raw, err := net.DialTimeout("tcp", listener.Addr().String(), 2*time.Second)
	if err != nil {
		listener.Close()
		cancel()
		return nil, err
	}
	go attach(a, b.cfg.Credentials.Device, tls.Client(raw, clientTLS))
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			if err != nil {
				cancel()
				return nil, err
			}
		case <-ctx.Done():
			cancel()
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			cancel()
			return nil, errors.New("mesh carrier handshake timeout")
		}
	}
	return cancel, nil
}
