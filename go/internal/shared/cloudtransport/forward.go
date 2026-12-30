package cloudtransport

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/datagram"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

// ForwardOptions maps a loopback port to one TCP or UDP service. LocalPort
// may be zero to let the OS allocate a free port. Ready receives that address
// once listening starts. DialFailed and Unanswered can run concurrently.
type ForwardOptions struct {
	LocalPort, RemotePort uint32
	UDP                   bool
	BrokerURL             string
	Ready                 func(net.Addr)
	DialFailed            func(error)
	Unanswered            func()
}

// Forward serves a loopback listener for the selected Cloud asset until ctx
// ends. Legacy assets use a broker. New assets use authorized relay sessions.
func (c Client) Forward(ctx context.Context, auth *config.AuthConfig, asset Asset, opts ForwardOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := asset.validate(auth); err != nil {
		return err
	}
	localPort, remotePort := opts.LocalPort, opts.RemotePort
	if localPort > 65535 || remotePort == 0 || remotePort > 65535 {
		return errors.New("invalid forwarding port")
	}
	var brokerConn *grpc.ClientConn
	if asset.Legacy != nil {
		var err error
		brokerConn, err = clouddefaults.DialBroker(auth, opts.BrokerURL)
		if err != nil {
			return err
		}
		defer brokerConn.Close()
	} else if opts.BrokerURL != "" {
		return errors.New("Cloud selects the authorized relay; a broker URL override is supported only for legacy sessions")
	}
	if opts.UDP {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(localPort)})
		if err != nil {
			return fmt.Errorf("listening on udp 127.0.0.1:%d: %w", localPort, err)
		}
		defer pc.Close()
		if err := pc.SetWriteBuffer(65507); err != nil {
			return fmt.Errorf("configuring UDP forwarding buffer: %w", err)
		}
		session, err := OpenDatagram(ctx, asset, brokerConn, auth, remotePort)
		if err != nil {
			return datagram.OpenError(err, asset.name())
		}
		defer session.Close()
		if opts.Ready != nil {
			opts.Ready(pc.LocalAddr())
		}
		stop := context.AfterFunc(ctx, func() { pc.Close() })
		defer stop()
		err = datagram.Forward(ctx, pc, session, remotePort, datagram.IdleTimeout)
		if ctx.Err() != nil {
			return nil
		}
		return datagram.OpenError(err, asset.name())
	}
	listenAddr := fmt.Sprintf("127.0.0.1:%d", localPort)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", listenAddr, err)
	}
	defer ln.Close()
	if opts.Ready != nil {
		opts.Ready(ln.Addr())
	}
	var unanswered *unansweredNotice
	if opts.Unanswered != nil {
		unanswered = newUnansweredNotice(opts.Unanswered)
	}
	return c.serveTunnelForward(ctx, asset, ln, brokerConn, auth, remotePort, opts.DialFailed, unanswered)
}

// OpenLegacyDatagram starts a legacy broker datagram stream for forwarding or ping.
func OpenLegacyDatagram(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, assetID int32) (*datagram.Session, error) {
	if brokerConn == nil {
		return nil, errors.New("missing Cloud broker connection")
	}
	cloudCtx, err := cloudsession.Context(ctx, auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, err
	}
	return datagram.OpenLegacy(cloudCtx, brokerConn, assetID)
}

// OpenDatagram selects the authorized v2 UDP path or the legacy broker path.
func OpenDatagram(ctx context.Context, d Asset, brokerConn *grpc.ClientConn, auth *config.AuthConfig, remotePort uint32) (datagram.Sender, error) {
	if err := d.validate(auth); err != nil {
		return nil, err
	}
	if d.Legacy != nil {
		return OpenLegacyDatagram(ctx, brokerConn, auth, d.Legacy.GetId())
	}
	signer, err := PrincipalSigner(auth)
	if err != nil {
		return nil, err
	}
	cloudCtx, err := cloudsession.Context(ctx, auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, err
	}
	conn, err := cloudsession.Dial(auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return datagram.OpenUDP(ctx, cloudCtx, conn, auth.CloudGRPC, os.Getenv("WENDY_CLOUD_GRANT_ISSUER"), d.key(), remotePort, signer)
}

// serveTunnelForward relays every connection accepted on ln to remotePort.
// When the device supports it, the connections share one tunnel, renewed
// before its relay ends (forwardMux); otherwise each opens its own tunnel.
// They share one TunnelSession, so each grant is requested over the
// session's authorization connection.
func (c Client) serveTunnelForward(ctx context.Context, d Asset, ln net.Listener, brokerConn *grpc.ClientConn, auth *config.AuthConfig, remotePort uint32, dialFailed func(error), unanswered *unansweredNotice) error {
	var session tunnelsession.Session
	session.SetActive(true)
	defer session.SetActive(false)
	ctx, cancel := context.WithCancel(session.Context(ctx))
	defer cancel()
	dial := func(ctx context.Context) (net.Conn, error) {
		return c.OpenTunnel(ctx, d, brokerConn, auth, remotePort, cloudrelay.TCPFlow{})
	}
	if d.V2 != nil && remotePort != agentTLSPort {
		// A single lazy, authenticated management channel checks support for
		// this forward. Raw ports can work even when management is unavailable.
		if agent, err := c.DialRelay(ctx, auth, d, ""); err == nil {
			defer agent.Close()
			mux := &forwardMux{
				open: func() (*cloudrelay.MuxClient, error) { return c.openForwardMux(ctx, d, auth, agent, remotePort) },
				fallback: func(ctx context.Context) (net.Conn, error) {
					return agent.RegistryDialer(ctx, int(remotePort))
				},
			}
			dial = mux.dial
		}
	}
	return serveTCPForward(ctx, ln, dial, dialFailed, unanswered)
}

const (
	// muxRenewBefore is how long before its relay ends a forward opens a new
	// tunnel in the background; new connections move to it once it is open.
	// Connections already on the old tunnel run until the relay ends it.
	muxRenewBefore = 5 * time.Minute
	// muxRetryAfter spaces attempts to open a forward's tunnel after one
	// failed; connections each open their own tunnel meanwhile.
	muxRetryAfter = time.Minute
)

var errMuxUnsupported = errors.New("the device does not carry several forwarded connections in one tunnel")

// errMuxProbe: the support check itself failed, for example while the
// management channel is still opening. The next connection checks again.
var errMuxProbe = errors.New("checking whether the device carries several forwarded connections in one tunnel")

// forwardMux carries a forward's connections in one multiplexed tunnel
// (cloudrelay.TCPMuxFeature). Without one, a connection uses fallback, a
// tunnel of its own, and sees no error.
type forwardMux struct {
	open     func() (*cloudrelay.MuxClient, error)
	fallback func(context.Context) (net.Conn, error)

	mu       sync.Mutex
	current  *cloudrelay.MuxClient
	renewing bool
	retryAt  time.Time
}

func (m *forwardMux) dial(ctx context.Context) (net.Conn, error) {
	if c := m.client(); c != nil {
		conn, err := c.Dial(ctx)
		if err == nil {
			return conn, nil
		}
		m.mu.Lock()
		if m.current == c {
			m.replace(nil)
		}
		m.mu.Unlock()
	}
	return m.fallback(ctx)
}

// replace makes c the forward's tunnel. The one it replaces closes once its
// connections end, freeing its relay and agent slot.
func (m *forwardMux) replace(c *cloudrelay.MuxClient) {
	if m.current != nil {
		m.current.Shutdown()
	}
	m.current = c
}

// client returns the forward's tunnel, opening a new one when there is none
// or the current one is closed. Near its relay end the current one keeps
// serving while renew opens its replacement.
func (m *forwardMux) client() *cloudrelay.MuxClient {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.current
	if c != nil && c.Usable(muxRenewBefore) {
		return c
	}
	if c != nil && c.Usable(0) && (m.renewing || !time.Now().Before(m.retryAt)) {
		if !m.renewing {
			m.renewing = true
			go m.renew()
		}
		return c
	}
	if m.renewing {
		return nil
	}
	m.replace(nil)
	if time.Now().Before(m.retryAt) {
		return nil
	}
	c, err := m.open()
	if err != nil {
		m.failed(err)
		return nil
	}
	m.current = c
	return c
}

// failed spaces the next open after err, unless only the support check failed.
func (m *forwardMux) failed(err error) {
	if !errors.Is(err, errMuxProbe) {
		m.retryAt = time.Now().Add(muxRetryAfter)
	}
}

func (m *forwardMux) renew() {
	c, err := m.open()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.renewing = false
	if err != nil {
		m.failed(err)
		return
	}
	m.replace(c)
}

// openForwardMux opens one multiplexed tunnel to remotePort, secured with
// the agent mTLS policy, when the agent advertises support for it.
func (c Client) openForwardMux(ctx context.Context, d Asset, auth *config.AuthConfig, agent *grpcclient.AgentConnection, remotePort uint32) (*cloudrelay.MuxClient, error) {
	probeCtx, cancel := context.WithTimeout(ctx, cloudrelay.TCPFeatureTimeout)
	version, err := agent.AgentService.GetAgentVersion(probeCtx, &agentpb.GetAgentVersionRequest{})
	cancel()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errMuxProbe, err)
	}
	if !slices.Contains(version.GetFeatureset(), cloudrelay.TCPMuxFeature) {
		return nil, errMuxUnsupported
	}
	service, err := cloudrelay.PortService("tcp", remotePort)
	if err != nil {
		return nil, err
	}
	auth, err = c.CurrentLogin(ctx, auth)
	if err != nil {
		return nil, err
	}
	entry, release, err := AuthorizationFor(ctx, auth)
	if err != nil {
		return nil, err
	}
	defer release()
	cloudCtx, err := cloudsession.Context(ctx, auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, err
	}
	conn, expires, err := cloudrelay.OpenTCPMux(ctx, cloudCtx, entry.Conn, entry.Verifier, d.key(), service, entry.Sign)
	if err != nil {
		return nil, err
	}
	expected := d.identity(auth)
	handshakeCtx, cancel := context.WithTimeout(ctx, cloudAgentConnectTimeout)
	defer cancel()
	target := fmt.Sprintf("cloud-forward-%x", sha256.Sum256([]byte(expected.IdentityKey())))
	secured, err := grpcclient.SecureTunnel(handshakeCtx, conn, target, &auth.Certificates[0], &expected)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return cloudrelay.NewMuxClient(secured, expires)
}
