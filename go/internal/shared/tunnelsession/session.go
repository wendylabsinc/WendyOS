// Package tunnelsession owns the transport lifetime of one foreground account.
package tunnelsession

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

// Session owns authorization transports for one foreground account
// scope. It shares authorization and authenticated device channels. Calls and
// streams remain independent; closing one caller only releases its reference.
// Call SetActive(false) before changing accounts and on background/shutdown.
type Session struct {
	mu      sync.Mutex
	current *Generation
}
type Generation struct {
	mu      sync.Mutex
	closed  bool
	entries map[[32]byte]*Authorization
	Devices agentroute.Scope

	tcpFeatures map[string]*cloudrelay.TCPFeatures
}
type tunnelContextKey struct{}
type Authorization struct {
	Conn     *grpc.ClientConn
	Verifier *cloudrelay.Verifier
	Sign     func([]byte) ([]byte, error)
}

func (s *Session) SetActive(active bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if active {
		if s.current == nil {
			s.current = &Generation{entries: make(map[[32]byte]*Authorization)}
		}
		return
	}
	if g := s.current; g != nil {
		g.mu.Lock()
		g.closed = true
		for _, entry := range g.entries {
			entry.Conn.Close()
		}
		g.entries = nil
		g.tcpFeatures = nil
		g.mu.Unlock()
		g.Devices.Close()
		s.current = nil
	}
}

// Context captures the current generation. Old handles cannot acquire a new
// account's transport even after the session is resumed.
func (s *Session) Context(ctx context.Context) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.current
	if g == nil {
		g = &Generation{closed: true}
	}
	return context.WithValue(ctx, tunnelContextKey{}, g)
}

// Carry copies the captured account generation and any app tunnel identity
// to a new request without replacing its cancellation or deadline.
func Carry(ctx, source context.Context) context.Context {
	ctx = cloudaccess.CarryAppTunnelIdentity(ctx, source)
	if g, ok := source.Value(tunnelContextKey{}).(*Generation); ok {
		return context.WithValue(ctx, tunnelContextKey{}, g)
	}
	return ctx
}

func FromContext(ctx context.Context) (*Generation, bool) {
	g, ok := ctx.Value(tunnelContextKey{}).(*Generation)
	return g, ok
}

func (g *Generation) Closed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed
}

// Acquire reuses an authorization transport, never the grant. When the caller
// uses mutable credentials outside the snapshot, cache must be false. The
// constructor owns transport configuration and access to signing material.
func Acquire(ctx context.Context, auth *config.AuthConfig, issuer string, cache bool, create func(*config.AuthConfig, string) (*Authorization, error)) (*Authorization, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	g, _ := ctx.Value(tunnelContextKey{}).(*Generation)
	if g != nil {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.closed {
			return nil, nil, context.Canceled
		}
	}
	// Hash the full credential snapshot (never log it). Endpoint, tenant,
	// certificate, token and issuer changes cannot reuse an old transport.
	encoded, err := json.Marshal(struct {
		Auth   *config.AuthConfig
		Issuer string
	}{auth, issuer})
	if err != nil {
		return nil, nil, err
	}
	key := sha256.Sum256(encoded)
	clear(encoded)
	// File overrides may change without their paths changing; don't cache them.
	cache = g != nil && cache
	if cache {
		if entry := g.entries[key]; entry != nil {
			// A connection that failed to reconnect refuses requests until its
			// backoff expires, up to two minutes after Cloud is reachable
			// again. Replace it so this dial tries now, as an unshared one would.
			if entry.Conn.GetState() != connectivity.TransientFailure {
				return entry, func() {}, nil
			}
			entry.Conn.Close()
			delete(g.entries, key)
		}
	}
	entry, err := create(auth, issuer)
	if err != nil {
		return nil, nil, err
	}
	// Bound retained resources without evicting a transport used by another dial.
	if cache && len(g.entries) < 4 {
		g.entries[key] = entry
		return entry, func() {}, nil
	}
	return entry, func() { entry.Conn.Close() }, nil
}

// TransportHealth is a read-only view. Observers cannot take ownership of
// the channel, send calls or access a retained signing callback.
type TransportHealth struct{ conn *grpc.ClientConn }

func (h TransportHealth) State() connectivity.State { return h.conn.GetState() }
func (h TransportHealth) WaitForStateChange(ctx context.Context, state connectivity.State) bool {
	return h.conn.WaitForStateChange(ctx, state)
}

// Retained snapshots the transports currently owned by this generation.
func (g *Generation) Retained() []TransportHealth {
	g.mu.Lock()
	defer g.mu.Unlock()
	entries := make([]TransportHealth, 0, len(g.entries))
	for _, entry := range g.entries {
		entries = append(entries, TransportHealth{entry.Conn})
	}
	return entries
}

// Features returns the negotiated capabilities for one verified device and
// one credential snapshot. Flow transports remain independent of the probe.
func (g *Generation) Features(auth *config.AuthConfig, asset, identity string) *cloudrelay.TCPFeatures {
	// The VPN owns its flow channels separately. Share only their observation
	// with the management probe for the same credential, asset and device.
	key, err := agentroute.ConnectionKey(auth, asset+"\x00"+identity)
	if err != nil {
		return new(cloudrelay.TCPFeatures)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return new(cloudrelay.TCPFeatures)
	}
	if existing := g.tcpFeatures[key]; existing != nil {
		return existing
	}
	if g.tcpFeatures == nil {
		g.tcpFeatures = make(map[string]*cloudrelay.TCPFeatures)
	}
	features := new(cloudrelay.TCPFeatures)
	g.tcpFeatures[key] = features
	return features
}
