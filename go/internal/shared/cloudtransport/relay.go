package cloudtransport

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshname"

	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/keepalive"
)

// Cloud connection setup includes authorization, broker admission, end-to-end
// device TLS, and HTTP/2 startup. A borrowed BLE uplink can legitimately take
// longer than gRPC's default 20-second connection budget across these steps.
const agentTLSPort = 50052
const cloudAgentConnectTimeout = cloudrelay.ConnectionSetupTimeout

// The tunneled agent conn's keepalive is a slow END-TO-END BACKSTOP, not the
// liveness probe: its PINGs are payload bytes inside the broker stream, subject
// to the same flow control as a multi-GB chunk upload, so during a push their
// RTT measures queue drain, not liveness. Link liveness/NAT warmth belongs to
// the broker conn (real TCP, stays at 30s/20s), and a dead tunnel already fails
// fast via broker-stream errors closing the pipe. Ping stays ≥ the agent's
// enforced MinTime (10s, mtls/server.go:108). Numbers worth measuring against
// broker behavior before shipping.
const (
	TunneledKeepalivePing       = 5 * time.Minute
	TunneledKeepaliveACKTimeout = 1 * time.Minute
)

// DialRelay opens a dedicated Cloud channel without trying local addresses.
func (c Client) DialRelay(ctx context.Context, auth *config.AuthConfig, asset Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if auth == nil || len(auth.Certificates) == 0 {
		return nil, errors.New("missing Cloud identity")
	}
	if (asset.Legacy == nil) == (asset.V2 == nil) {
		return nil, errors.New("expected exactly one Cloud asset")
	}
	var brokerConn *grpc.ClientConn
	if asset.Legacy != nil {
		var err error
		brokerConn, err = clouddefaults.DialBroker(auth, brokerURL)
		if err != nil {
			return nil, err
		}
	} else if brokerURL != "" {
		return nil, fmt.Errorf("Cloud selects the authorized relay; --broker-url is supported only for legacy sessions")
	}

	cleanupBroker := true
	defer func() {
		if cleanupBroker && brokerConn != nil {
			_ = brokerConn.Close()
		}
	}()

	// Provisioned agents serve mTLS on agentPort+1 (50052) for remote clients; the
	// plaintext port (50051) is shut down after provisioning. (On-device containers
	// with the admin entitlement can reach the agent via the local unix socket.)
	features := new(cloudrelay.TCPFeatures)
	if asset.V2 != nil {
		features = FeaturesFor(ctx, auth, asset)
	}
	cert := auth.Certificates[0]
	dialOpt := clouddefaults.TunnelDialer(func(tunnelCtx context.Context) (net.Conn, error) {
		if leafExpired([]config.CertificateInfo{cert}) {
			return nil, ErrHeldSignInExpired
		}
		// A new management transport may reach a restarted or rolled-back
		// agent. Keep a recent negative observation to throttle failed probes.
		if observed := features.Last.Load(); observed != nil && observed.HalfClose {
			features.Last.CompareAndSwap(observed, nil)
		}
		return c.OpenTunnel(asset, tunnelsession.Carry(tunnelCtx, ctx), brokerConn, auth, agentTLSPort, cloudrelay.TCPFlow{})
	})

	expectedIdentity := asset.identity(auth)
	agentConn, err := ConnectAgentTransport(ctx, cert, expectedIdentity,
		dialOpt,
		grpc.WithChainUnaryInterceptor(features.ObserveVersion),
		grpc.WithInitialWindowSize(8*1024*1024),
		grpc.WithInitialConnWindowSize(16*1024*1024),
		grpc.WithReadBufferSize(256*1024),
		grpc.WithWriteBufferSize(256*1024),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                TunneledKeepalivePing,
			Timeout:             TunneledKeepaliveACKTimeout,
			PermitWithoutStream: true,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("creating tunnelled gRPC connection: %w", err)
	}

	// The public connection address stays empty for Cloud routing; the
	// synthetic TLS cache target is internal to this connection.
	agentConn.Addr = ""
	agentConn.Host = asset.name()
	if asset.Legacy != nil {
		agentConn.MeshHost = meshname.Device(asset.Legacy.GetId())
	}
	agentConn.IsMTLS = true
	agentConn.IsCloudV2 = asset.V2 != nil
	if agentConn.IsCloudV2 && strings.TrimSpace(agentConn.Host) == "" {
		// Cloud names are optional; keep the pinned device identifiable in
		// upload and start-failure messages even without a display name.
		agentConn.Host = asset.key()
	}
	agentConn.CertInfo = &cert
	agentConn.RegistryDialer = func(registryCtx context.Context, port int) (net.Conn, error) {
		var flow cloudrelay.TCPFlow
		if agentConn.IsCloudV2 && port != agentTLSPort {
			flow = features.Flow(registryCtx, agentConn.AgentService)
		}
		return c.OpenTunnel(asset, tunnelsession.Carry(registryCtx, ctx), brokerConn, auth, uint32(port), flow)
	}
	// Pin reconnect to this exact asset (by id) so a post-restart reconnect
	// can't drift to a different cloud device — the asset name may be empty or
	// ambiguous, and re-running device discovery while the agent is mid-restart
	// can match whichever other device happens to be reachable.
	agentConn.Reconnect = func(rctx context.Context) (*grpcclient.AgentConnection, error) {
		features.Last.Store(nil)
		// Rebuild mTLS with the login on disk, not the captured one.
		current, err := c.CurrentLogin(rctx, auth)
		if err != nil {
			return nil, err
		}
		return c.reconnect(tunnelsession.Carry(rctx, ctx), current, asset, brokerURL)
	}
	if brokerConn != nil {
		agentConn.AddCloser(brokerConn)
	}
	cleanupBroker = false
	return agentConn, nil
}

// ConnectAgentTransport uses the normal agent mTLS policy over the
// authorized relay byte stream. The cache target names the complete expected
// device identity rather than the shared tunnel label or a Cloud display name;
// the normal cache also binds the selected operator leaf certificate.
func ConnectAgentTransport(ctx context.Context, cert config.CertificateInfo, expectedIdentity certs.WendyIdentity, options ...grpc.DialOption) (*grpcclient.AgentConnection, error) {
	target := fmt.Sprintf("passthrough:///cloud-agent-%x", sha256.Sum256([]byte(expectedIdentity.IdentityKey())))
	options = append(options, grpc.WithConnectParams(grpc.ConnectParams{
		Backoff: backoff.DefaultConfig, MinConnectTimeout: cloudAgentConnectTimeout,
	}))
	return grpcclient.ConnectWithTLSExpecting(ctx, target, &cert, nil, &expectedIdentity, options...)
}

func OpenBrokerTunnel(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, assetID int32, remotePort uint32) (net.Conn, error) {
	cloudCtx, err := cloudsession.Context(ctx, auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, err
	}
	return clouddefaults.OpenBrokerTunnel(cloudCtx, brokerConn, assetID, remotePort)
}

// OpenTunnel forwards one port through the selected broker or relay.
func (c Client) OpenTunnel(d Asset, ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, remotePort uint32, flow cloudrelay.TCPFlow) (net.Conn, error) {
	if d.Legacy != nil {
		return OpenBrokerTunnel(ctx, brokerConn, auth, d.Legacy.GetId(), remotePort)
	}
	service, err := cloudrelay.PortService("tcp", remotePort)
	if err != nil {
		return nil, err
	}
	return c.openAuthorizedTunnel(ctx, auth, d.key(), service, flow)
}

// FeaturesFor scopes TCP capability observations to the active session and asset.
func FeaturesFor(ctx context.Context, auth *config.AuthConfig, asset Asset) *cloudrelay.TCPFeatures {
	g, shared := tunnelsession.FromContext(ctx)
	if !shared || !tunnelsession.TunnelOnly(ctx) {
		return new(cloudrelay.TCPFeatures)
	}
	return g.Features(auth, asset.key(), asset.identity(auth).IdentityKey())
}
