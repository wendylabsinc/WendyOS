package services

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/mesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// MeshAppDialer prefers an authenticated on-link connection to the peer,
// then a routed mesh session, then the authorized Cloud application relay.
type MeshAppDialer struct {
	mesh *MeshDialer
	lan  atomic.Pointer[appLANRuntime]
}

type appLANRuntime struct {
	client    *meshsession.Client
	discovery appLANDiscovery
	missMu    sync.Mutex
	misses    map[lanMissKey]time.Time // when each remembered miss expires
}

var _ mesh.PeerDialer = (*MeshAppDialer)(nil)

func NewMeshAppDialer(d *MeshDialer) *MeshAppDialer {
	return &MeshAppDialer{mesh: d}
}

func (a *MeshAppDialer) DialDevice(ctx context.Context, device meshid.Device, port uint16) (net.Conn, string, error) {
	if a == nil || a.mesh == nil {
		return nil, "", meshsession.ErrNoRoute
	}
	if conn, mode, err, own := a.mesh.dialSelf(ctx, device, port); own {
		return conn, mode, err
	}
	if conn, err := a.dialTCPOnLAN(ctx, device, port); !errors.Is(err, meshsession.ErrNoRoute) {
		if errors.Is(err, meshsession.ErrDenied) {
			return a.dialCloudAfterDenial(ctx, device, port, "lan-direct", err)
		}
		return conn, "lan-direct", err
	}
	a.mesh.mu.Lock()
	dial := a.mesh.localDial
	a.mesh.mu.Unlock()
	started := a.mesh.now()
	var conn net.Conn
	err := meshsession.ErrNoRoute
	if dial != nil {
		conn, err = dial(ctx, device, port)
	}
	// A Babel route can be replaced while QUIC sends its first packet.
	// Retry one kernel route failure after convergence; never retry an
	// authenticated app-port denial or a missing signed route.
	if dial != nil && (errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH)) {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(time.Second):
			conn, err = dial(ctx, device, port)
		}
	}
	ms := float64(a.mesh.now().Sub(started).Milliseconds())
	if err != nil {
		// Each transport checks its own port grant, including for known addresses.
		if errors.Is(err, meshsession.ErrNoRoute) {
			a.mesh.metrics.RecordDial(device, "local-mesh", "no_route", ms)
			return a.dialCloud(ctx, device, port)
		}
		a.mesh.metrics.RecordDial(device, "local-mesh", "error", ms)
		if errors.Is(err, meshsession.ErrDenied) {
			return a.dialCloudAfterDenial(ctx, device, port, "local-mesh", err)
		}
		return nil, "local-mesh", err
	}
	a.mesh.metrics.RecordDial(device, "local-mesh", "ok", ms)
	return conn, "local-mesh", nil
}

func (a *MeshAppDialer) dialCloudAfterDenial(ctx context.Context, device meshid.Device, port uint16, localMode string, denial error) (net.Conn, string, error) {
	conn, mode, err := a.dialCloud(ctx, device, port)
	if errors.Is(err, meshsession.ErrNoRoute) {
		return nil, localMode, denial
	}
	return conn, mode, err
}

func (a *MeshAppDialer) dialCloud(ctx context.Context, device meshid.Device, port uint16) (net.Conn, string, error) {
	a.mesh.mu.Lock()
	endpoint, dial := a.mesh.cloudURL, a.mesh.cloudAppDial
	a.mesh.mu.Unlock()
	if endpoint == "" || dial == nil {
		return nil, "", meshsession.ErrNoRoute
	}
	started := a.mesh.now()
	conn, err := dial(ctx, device, port)
	result := "ok"
	if err != nil {
		result = "error"
	}
	a.mesh.metrics.RecordDial(device, "cloud-app", result, float64(a.mesh.now().Sub(started).Milliseconds()))
	if err != nil {
		return nil, "cloud-app", fmt.Errorf("Cloud app relay: %w", err)
	}
	return conn, "cloud-app", nil
}
