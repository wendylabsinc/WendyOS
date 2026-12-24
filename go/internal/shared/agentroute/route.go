// Package agentroute races verified device paths. Callers supply enrollment,
// credentials, discovery and transport construction for one selected identity.
package agentroute

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

const (
	LANBudget = 2 * time.Second
	HeadStart = 300 * time.Millisecond
)

// PreferLocal gives authenticated local candidates a head start. All losing
// channels are closed, including those which complete after we return.
// Local dial must probe the channel. Tunnel dial constructs a lazy channel,
// verified by a version RPC when native is set.
func PreferLocal(ctx context.Context, budget, headStartDelay time.Duration, native bool,
	localDial func(context.Context) *grpcclient.AgentConnection,
	tunnelDial func(context.Context) (*grpcclient.AgentConnection, error),
	localSelected func(*grpcclient.AgentConnection),
) (conn *grpcclient.AgentConnection, err error) {
	localCtx, cancelLocal := context.WithTimeout(ctx, budget)
	tunnelCtx, cancelTunnel := context.WithCancel(ctx)
	lan := make(chan *grpcclient.AgentConnection, 1)
	go func() { lan <- localDial(localCtx) }()
	// tunnel is dialed but may not be established yet; tunnelSettled reports
	// once whether it is. tunnelErr records a tunnel that failed.
	var tunnel *grpcclient.AgentConnection
	var tunnelSettled chan error
	var tunnelErr error
	headStart := time.NewTimer(headStartDelay)
	defer func() {
		headStart.Stop()
		cancelLocal()
		cancelTunnel()
		if lan != nil {
			go closeLateConnection(lan)
		}
		if tunnel != nil && tunnel != conn {
			tunnel.Close()
		}
	}()
	startTunnel := func() {
		if tunnel, tunnelErr = tunnelDial(ctx); tunnelErr != nil {
			if tunnel != nil {
				tunnel.Close()
			}
			tunnel = nil
			return
		}
		tunnelSettled = make(chan error, 1)
		go func(conn *grpcclient.AgentConnection) { tunnelSettled <- establishCloudTunnel(tunnelCtx, conn, native) }(tunnel)
	}
	for {
		select {
		case local := <-lan:
			lan = nil
			if local != nil {
				if e := ctx.Err(); e != nil {
					local.Close()
					return nil, e
				}
				if localSelected != nil {
					localSelected(local)
				}
				return local, nil
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if tunnel == nil && tunnelErr == nil {
				startTunnel()
			}
			if tunnelErr != nil {
				return nil, tunnelErr
			}
			if !native {
				// A CLI connection stays lazy: its first call waits for the
				// tunnel or reports why it failed, as it did without the race.
				return tunnel, nil
			}
		case <-headStart.C:
			if tunnel == nil && tunnelErr == nil && ctx.Err() == nil {
				startTunnel()
			}
		case settled := <-tunnelSettled:
			tunnelSettled = nil
			if e := ctx.Err(); e != nil {
				return nil, e
			}
			if settled == nil {
				return tunnel, nil
			}
			if native {
				tunnel.Close()
				tunnel, tunnelErr = nil, settled
			}
			if lan == nil {
				if tunnelErr != nil {
					return nil, tunnelErr
				}
				return tunnel, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// establishCloudTunnel reports whether a dialed tunnel can win the race. A
// native channel is shared with waiters, so it completes the lazy handshake
// first. A CLI channel makes no extra call; its transport only starts early.
func establishCloudTunnel(ctx context.Context, conn *grpcclient.AgentConnection, native bool) error {
	if !native {
		return awaitChannelReady(ctx, conn.Conn)
	}
	return Probe(ctx, conn)
}

// Probe forces the lazy handshake and caches the successful version response.
func Probe(ctx context.Context, conn *grpcclient.AgentConnection) error {
	version, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		return err
	}
	conn.CacheAgentVersion(version)
	return nil
}

var errChannelNotReady = errors.New("device channel is not ready")

// awaitChannelReady starts cc's transport and waits for its first attempt.
func awaitChannelReady(ctx context.Context, cc *grpc.ClientConn) error {
	if cc == nil {
		return nil // Nothing to establish.
	}
	cc.Connect()
	for {
		switch state := cc.GetState(); state {
		case connectivity.Ready:
			return nil
		case connectivity.TransientFailure, connectivity.Shutdown:
			return errChannelNotReady
		default:
			if !cc.WaitForStateChange(ctx, state) {
				return ctx.Err()
			}
		}
	}
}

// closeLateConnection closes a LAN winner that arrives after the race ended.
func closeLateConnection(result <-chan *grpcclient.AgentConnection) {
	if conn := <-result; conn != nil {
		conn.Close()
	}
}

const CandidateLimit = 8

// Multiple stale DHCP or service-port hints must not consume the whole local
// budget before a live address gets a chance. Each successful loser owns its
// cleanup; returning the winner never waits for another endpoint to time out.
func RaceLocal(ctx context.Context, candidates []string, dial func(context.Context, string) (*grpcclient.AgentConnection, error)) *grpcclient.AgentConnection {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan *grpcclient.AgentConnection)

	count := min(len(candidates), CandidateLimit)
	for _, address := range candidates[:count] {
		go func() {
			conn, err := dial(ctx, address)
			if err != nil && conn != nil {
				conn.Close()
				conn = nil
			}
			select {
			case results <- conn:
			case <-ctx.Done():
				if conn != nil {
					conn.Close()
				}
			}
		}()
	}
	for range count {
		select {
		case conn := <-results:
			if conn != nil {
				if ctx.Err() != nil {
					conn.Close()
					return nil
				}
				return conn
			}
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

func Interface(zone string) (*net.Interface, error) {
	if index, err := strconv.Atoi(zone); err == nil {
		return net.InterfaceByIndex(index)
	}
	return net.InterfaceByName(zone)
}

// A link-local address is meaningful only on a known, currently up interface.
// Private addresses can cross LAN subnets or a VPN; public addresses must be
// on a local subnet. These are routing hints only: mTLS verifies the identity.
func Addresses(ip string, port int, iface string, onLink func(string) bool, lookup func(string) (*net.Interface, error)) []string {
	address, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || address.IsUnspecified() || address.IsLoopback() || address.IsMulticast() {
		return nil
	}
	if address.IsLinkLocalUnicast() {
		zone := address.Zone()
		if zone == "" {
			zone = iface
		} else if iface != "" && iface != zone {
			return nil
		}
		if zone == "" {
			return nil
		}
		link, err := lookup(zone)
		if err != nil || link == nil || link.Flags&net.FlagUp == 0 || link.Flags&net.FlagLoopback != 0 {
			return nil
		}
		if address.Is6() {
			address = address.WithZone(zone)
		}
	} else if address.Zone() != "" || (!address.IsPrivate() && !onLink(address.String())) {
		return nil
	}
	if port > 65535 {
		return nil
	}
	defaultPort := port <= 0
	if defaultPort {
		port = 50052
	}
	result := []string{net.JoinHostPort(address.String(), strconv.Itoa(port))}
	// Older advertisements can retain the plaintext agent port after their
	// probe discovers enrollment. Keep the existing ladder's TLS-only +1 rung.
	if !defaultPort && port < 65535 {
		result = append(result, net.JoinHostPort(address.String(), strconv.Itoa(port+1)))
	}
	return result
}
