// Package grpcclient provides a gRPC client factory for connecting to the Wendy agent.
package grpcclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/linklocal"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
	"github.com/wendylabsinc/wendy/go/internal/shared/tlscache"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

const (
	// Stream/connection flow-control windows are intentionally small so that
	// gRPC backpressure reaches the agent's Send() within ~250ms when the
	// consumer falls behind, engaging the camera pipeline's agent-side
	// frame-dropping. The floor (~128KB) keeps a single 1080p IDR (50–150KB)
	// from stalling on the window.
	grpcInitialStreamWindow = 256 * 1024
	grpcInitialConnWindow   = 512 * 1024
	grpcReadBufferSize      = 256 * 1024
	grpcWriteBufferSize     = 256 * 1024

	// NOTE: Keep direct-agent pings conservative. macOS agents may close
	// long-running build/deploy/log streams with ENHANCE_YOUR_CALM/too_many_pings
	// when clients ping near the server's HTTP/2 keepalive policy floor. This is
	// intentionally global for now because direct-agent connections share the same
	// gRPC client path; a target-specific keepalive policy can be added later if
	// we see availability regressions.
	grpcKeepaliveTime    = 15 * time.Minute
	grpcKeepaliveTimeout = 10 * time.Second

	// A connection probe and the command phase that consumes its metadata are
	// normally adjacent. Bound reuse so long-running watch/build sessions still
	// refresh mutable fields such as interfaces and disk usage.
	agentVersionCacheTTL = 10 * time.Second

	// Limit the initial TCP probe independently of the TLS handshake budget.
	// Allow a lost SYN to be retransmitted before treating the route as dead.
	// Once TCP succeeds, reconnects retain gRPC's normal connection budget.
	agentTCPDialTimeout = 2 * time.Second
)

// tlsDebugWriter is where WENDY_TLS_DEBUG resumption logging is written.
// Overridable in tests to capture output.
var tlsDebugWriter io.Writer = terminaloutput.Stderr

type AgentConnection struct {
	Conn *grpc.ClientConn
	Host string // hostname or IP of the connected agent
	// MeshHost is the device's stable mesh DNS name
	// (device-<assetID>.mesh.wendy.internal). Cloud transports populate it so
	// developer-side traffic can use the desktop VPN when it is active instead
	// of relying on a device-reported LAN address.
	MeshHost string
	// Addr is the full host:port this connection dialed — the endpoint that
	// actually answered, mTLS port included. Empty for unix-socket and
	// pre-built (NewFromConn) connections.
	Addr string
	// DevicePinKey retains the selected local device name independently of the
	// resolved IP. Enrollment and reconnects use this same saved binding.
	DevicePinKey string
	// NoSavedIdentity marks a connection to a device this CLI had no saved
	// identity for: an enrolled device verified only against the trust roots,
	// or an unenrolled device that answered without TLS. Commands tell the
	// user once (see the commands package's first-contact notice).
	NoSavedIdentity bool
	// SimulatorName retains the VM pin identity independently of its loopback endpoint.
	SimulatorName  string
	IsMTLS         bool                    // true when connected via mutual TLS
	IsSessionProxy bool                    // true when Conn reaches a local session broker retaining the mTLS transport
	CertInfo       *config.CertificateInfo // cert used to establish mTLS; nil for plaintext
	// IsLocalOperator is true when the connection proved this computer's
	// local key to a Closed device (ConnectWithLocalKey). CertInfo is nil then.
	IsLocalOperator bool
	RegistryDialer  func(context.Context, int) (net.Conn, error)
	// IsCloudV2 identifies Cloud v2 connections, where the CLI surfaces
	// transport drops without an automatic registry fallback. LAN and legacy Cloud
	// connections leave it false.
	IsCloudV2 bool
	// OperatorMeshTarget retains the selected device independently of the first
	// hop and Cloud's reconnect marker. AppDialer reuses its authenticated agent
	// stream and running-app admission, rather than dialing a reported LAN IP.
	OperatorMeshTarget meshid.Device
	// OperatorCarriers is the local broker's carrier snapshot at connection time.
	OperatorCarriers []string
	AppDialer        func(context.Context, uint16) (net.Conn, error)

	ExtraClosers []io.Closer
	extraMu      sync.Mutex
	extraClosed  bool
	// Reconnect re-establishes a connection to the SAME device this connection
	// targets, after a disconnect or agent restart. It is set for transports
	// where the connection identity can't be re-derived from Host alone (e.g. the cloud
	// tunnel, which is pinned to a specific asset id). nil for plain LAN
	// connections, where the caller re-dials Host directly.
	Reconnect            func(context.Context) (*AgentConnection, error)
	AgentService         agentpb.WendyAgentServiceClient
	ContainerService     agentpb.WendyContainerServiceClient
	ShellService         agentpb.WendyShellServiceClient
	AudioService         agentpb.WendyAudioServiceClient
	AudioServiceV2       agentpbv2.WendyAudioServiceClient
	VideoService         agentpb.WendyVideoServiceClient
	ProvisioningService  agentpb.WendyProvisioningServiceClient
	TelemetryService     agentpb.WendyTelemetryServiceClient
	FileSyncService      agentpb.WendyFileSyncServiceClient
	TimeSyncService      agentpbv2.WendyTimeSyncServiceClient
	BuildService         agentpbv2.WendyBuildServiceClient
	SensorPairingService agentpbv2.WendySensorPairingServiceClient
	UnitreeService       agentpbv2.WendyUnitreeServiceClient
	RobotArmService      agentpbv2.WendyRobotArmServiceClient
	DriverService        agentpbv2.WendyDriverServiceClient
	McuService           agentpbv2.WendyArduinoMcuServiceClient
	DataService          agentpbv2.DataServiceClient
	// CalibratedFrameService serves RGB-D frames: colour plus depth aligned to
	// it, with the scale and intrinsics that make both measurable. Separate
	// from VideoService because a measurement is not a picture — see
	// Proto/wendy/agent/services/v2/calibrated_frame_service.proto.
	CalibratedFrameService agentpbv2.WendyCalibratedFrameServiceClient
	// cachedAgentVersion retains a successful liveness probe performed while
	// establishing this connection. Direct-agent connects already call
	// GetAgentVersion to force gRPC's lazy dial and authenticate the peer; run
	// commands can reuse that exact response instead of immediately issuing the
	// same RPC again. The cache is deliberately connection-local: it is never
	// persisted across processes or carried across reconnects.
	cachedAgentVersion atomic.Pointer[agentVersionCacheEntry]
	// observedServerOrg holds the org ID read from the device's server
	// certificate during the TLS handshake (set by the OnServerIdentity sink
	// wired in ConnectWithTLSAndPins). Written on the handshake goroutine, read
	// by callers after the first RPC returns; atomic makes that read race-free.
	// nil for connections that never install the sink (plaintext / NewFromConn).
	observedServerOrg *atomic.Int32
	// observedServerTenant is observedServerOrg's counterpart for a device
	// certificate that names a pki-core tenant instead of a numeric org: the
	// tenant UUID its server certificate claimed, recorded before any
	// verification. Diagnostics only, with the same goroutine story.
	observedServerTenant *atomic.Pointer[string]
	// observedServerIdentity holds the device's full Wendy identity (org +
	// asset) from a server certificate this client actually VERIFIED — the
	// OnVerifiedServerIdentity sink, which fires only after the chain and org
	// checks pass. Same goroutine story as observedServerOrg above, hence the
	// atomic; a pointer so "never fired" is distinguishable from a zero
	// identity. nil for connections that never install the sink.
	observedServerIdentity *atomic.Pointer[certs.WendyIdentity]
	// identityMismatch holds the typed rejection raised inside VerifyConnection
	// when the peer failed ExpectedIdentity. gRPC's lazy dial mangles that error
	// into the first RPC's status, so the ladder reads it from here instead of
	// string-matching. nil for connections that never install the sink.
	identityMismatch *atomic.Pointer[certs.IdentityMismatchError]
	// pinMismatch holds the SPKI pin-store rejection raised inside
	// VerifyConnection when the peer's public key changed while its pinned
	// certificate was still valid. Captured for the same reason as
	// identityMismatch: the ladder must recognise it by type, not by digging it
	// out of gRPC's handshake-failure string. nil for connections that never
	// install the sink.
	pinMismatch *atomic.Pointer[devicepin.PinMismatchError]
	// notLocalDevice is set when a local-key dial met a cloud-enrolled
	// device (see NotLocalDevice). nil for every other connection.
	notLocalDevice *atomic.Bool
	localPinErr    *atomic.Pointer[error]
	// localDeviceVerified holds the device key a local-key dial verified
	// (see LocalDeviceKey).
	localDeviceVerified *atomic.Pointer[[]byte]
	// deviceRefusedKey is set when a device that proved its key answered a
	// local-key dial with a TLS alert (see DeviceRefusedKey).
	deviceRefusedKey *atomic.Bool
	// tcpDial records failures before TCP connected, separately from TLS errors.
	// nil when gRPC owns dialing, including HTTP CONNECT proxy transports.
	tcpDial *agentTCPDialState
	// A pooled lease releases its owner instead of closing the shared channel.
	release func() error
}

type agentTCPDialState struct {
	mu        sync.Mutex
	connected bool
	err       error
}

// TCPDialError reports an actual TCP dial failure only if this connection has
// never reached the endpoint. Once TCP succeeds, a later TLS or RPC failure
// must not cause callers to discard the remaining operator certificates.
// A nil result also covers a dial still in progress and gRPC-managed proxies.
func (c *AgentConnection) TCPDialError() error {
	if c == nil || c.tcpDial == nil {
		return nil
	}
	c.tcpDial.mu.Lock()
	defer c.tcpDial.mu.Unlock()
	return c.tcpDial.err
}

func boundedAgentTCPDialer(dial func(context.Context, string) (net.Conn, error)) (func(context.Context, string) (net.Conn, error), *agentTCPDialState) {
	state := new(agentTCPDialState)
	return func(ctx context.Context, addr string) (net.Conn, error) {
		state.mu.Lock()
		connected := state.connected
		state.mu.Unlock()
		if !connected {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, agentTCPDialTimeout)
			defer cancel()
		}
		conn, err := dial(ctx, addr)
		state.mu.Lock()
		if err == nil {
			state.connected = true
			state.err = nil
		} else if !state.connected {
			state.err = err
		}
		state.mu.Unlock()
		return conn, err
	}, state
}

// agentProxyFromEnvironment matches gRPC's HTTPS proxy selection. Tests replace
// it because net/http caches the process's proxy environment on first use.
var agentProxyFromEnvironment = http.ProxyFromEnvironment

func agentTCPDialOptions(address string) ([]grpc.DialOption, *agentTCPDialState) {
	host, _, _ := net.SplitHostPort(address)
	if !linklocal.IsIPv4LinkLocal(host) {
		proxy, err := agentProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: address}})
		if proxy != nil || err != nil {
			// A custom dialer disables gRPC's proxy resolver. Leave configured
			// proxies, including invalid proxy settings, to its existing path.
			return nil, nil
		}
	}
	dial, state := boundedAgentTCPDialer(linkLocalDialFn)
	return []grpc.DialOption{grpc.WithContextDialer(dial)}, state
}

type agentVersionCacheEntry struct {
	response *agentpb.GetAgentVersionResponse
	cachedAt time.Time
}

// CacheAgentVersion records a successful GetAgentVersion response for reuse by
// a later caller on this same live connection. Responses returned by grpc-go
// are immutable in Wendy's callers after receipt, so retaining the pointer is
// safe; atomic storage also covers probes completed on gRPC/spinner goroutines.
func (c *AgentConnection) CacheAgentVersion(resp *agentpb.GetAgentVersionResponse) {
	if c != nil && resp != nil {
		c.cachedAgentVersion.Store(&agentVersionCacheEntry{response: resp, cachedAt: time.Now()})
	}
}

// CachedAgentVersion returns the version response already obtained while
// proving this connection live, when one is available.
func (c *AgentConnection) CachedAgentVersion() (*agentpb.GetAgentVersionResponse, bool) {
	if c == nil {
		return nil, false
	}
	entry := c.cachedAgentVersion.Load()
	if entry == nil || time.Since(entry.cachedAt) > agentVersionCacheTTL {
		return nil, false
	}
	return entry.response, true
}

// verifiedIdentitySink returns the OnVerifiedServerIdentity callback that
// records the device identity behind a verified server certificate. Identities
// need either a legacy org or a complete, internally consistent tenant SPIFFE
// identity. PKI-issued identities deliberately have no numeric org ID.
//
// dst may be nil (observation not requested), in which case the returned sink is
// a no-op — the same contract as identityMismatchSink below. This runs inside
// VerifyConnection, so an unguarded nil would panic mid-handshake.
func verifiedIdentitySink(dst *atomic.Pointer[certs.WendyIdentity]) func(certs.WendyIdentity) {
	return func(id certs.WendyIdentity) {
		if dst == nil || id.OrgID < 0 {
			return
		}
		if id.Principal != "" || id.TenantUUID != "" {
			parsed, err := certs.ParsePrincipal(id.Principal)
			if err != nil || parsed.TenantUUID != id.TenantUUID || parsed.EntityType != id.EntityType || parsed.EntityID != id.EntityID {
				return
			}
		} else if id.OrgID == 0 {
			return
		}
		stored := id
		dst.Store(&stored)
	}
}

// observedOrgSink returns the OnServerIdentity callback that records the
// (unverified, diagnostics-only) org a server certificate claims. Same nil
// contract as the sinks above, and for the same reason: it fires during the TLS
// handshake, where a panic takes the connection down rather than surfacing as an
// error.
func observedOrgSink(dst *atomic.Int32) func(certs.WendyIdentity) {
	return func(id certs.WendyIdentity) {
		if dst == nil || id.OrgID == 0 {
			return
		}
		dst.Store(id.OrgID)
	}
}

// pinMismatchSink returns the callback that records an SPKI pin rejection from
// the device pin store. dst may be nil (no pin store in play), in which case the
// returned sink is a no-op.
func pinMismatchSink(dst *atomic.Pointer[devicepin.PinMismatchError]) func(*devicepin.PinMismatchError) {
	return func(e *devicepin.PinMismatchError) {
		if dst == nil || e == nil {
			return
		}
		dst.Store(e)
	}
}

// identityMismatchSink returns the callback that records an ExpectedIdentity
// rejection. dst may be nil (enforcement not requested), in which case the
// returned sink is a no-op, so callers need no nil check.
func identityMismatchSink(dst *atomic.Pointer[certs.IdentityMismatchError]) func(*certs.IdentityMismatchError) {
	return func(e *certs.IdentityMismatchError) {
		if dst == nil || e == nil {
			return
		}
		dst.Store(e)
	}
}

func Connect(ctx context.Context, address string) (*AgentConnection, error) {
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithInitialWindowSize(grpcInitialStreamWindow),
		grpc.WithInitialConnWindowSize(grpcInitialConnWindow),
		grpc.WithReadBufferSize(grpcReadBufferSize),
		grpc.WithWriteBufferSize(grpcWriteBufferSize),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                grpcKeepaliveTime,
			Timeout:             grpcKeepaliveTimeout,
			PermitWithoutStream: false,
		}),
	}
	opts = append(opts, linkLocalDialOpts(address)...)
	conn, err := grpc.NewClient(grpcTarget(address), opts...)
	if err != nil {
		return nil, fmt.Errorf("connecting to agent at %s: %w", address, err)
	}

	ac := newAgentConnection(conn)
	ac.Host = hostFromAddress(address)
	ac.Addr = address
	return ac, nil
}

// newUnixClient is the one place a local unix-domain gRPC channel is built —
// used by ConnectUnix (agent control socket) and ConnectSessionProxy (session
// broker socket) — so tuning such as window sizes and keepalive cannot drift
// between the two local transports.
func newUnixClient(socketPath, target string, extra ...grpc.DialOption) (*grpc.ClientConn, error) {
	dialer := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socketPath)
	}
	return newLocalStreamClient(dialer, target, extra...)
}

func newLocalStreamClient(dialer func(context.Context, string) (net.Conn, error), target string, extra ...grpc.DialOption) (*grpc.ClientConn, error) {
	opts := []grpc.DialOption{
		grpc.WithContextDialer(dialer),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithInitialWindowSize(grpcInitialStreamWindow),
		grpc.WithInitialConnWindowSize(grpcInitialConnWindow),
		grpc.WithReadBufferSize(grpcReadBufferSize),
		grpc.WithWriteBufferSize(grpcWriteBufferSize),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                grpcKeepaliveTime,
			Timeout:             grpcKeepaliveTimeout,
			PermitWithoutStream: false,
		}),
	}
	return grpc.NewClient("passthrough:///"+target, append(opts, extra...)...)
}

// ConnectUnix dials the agent over a local unix domain socket with plain h2c
// (no TLS). It is used inside an `admin`-entitled container, where the agent's
// control socket is bind-mounted in and WENDY_AGENT_SOCKET points at it. The
// socket itself is the entire trust boundary (see the admin entitlement); there
// is deliberately no authentication here.
func ConnectUnix(ctx context.Context, socketPath string) (*AgentConnection, error) {
	conn, err := newUnixClient(socketPath, "unix")
	if err != nil {
		return nil, fmt.Errorf("connecting to agent at unix:%s: %w", socketPath, err)
	}
	ac := newAgentConnection(conn)
	ac.Host = "unix:" + socketPath
	return ac, nil
}

// ConnectWithTLS cannot authenticate a selected device without an expected
// identity and returns certs.ErrExpectedDeviceIdentity.
// Deprecated: use ConnectWithTLSExpecting with a trusted device binding.
func ConnectWithTLS(ctx context.Context, address string, certInfo *config.CertificateInfo) (*AgentConnection, error) {
	return ConnectWithTLSAndPins(ctx, address, certInfo, nil)
}

// newAgentTLSConfig builds the client TLS config for one agent target,
// including the persistent session cache that lets repeat CLI invocations
// skip the full ML-DSA handshake (see specs/2026-08-07-tls-session-resumption-design.md).
func newAgentTLSConfig(
	address string,
	certInfo *config.CertificateInfo,
	pins certs.PinChecker,
	observedOrg *atomic.Int32,
	observedIdentity *atomic.Pointer[certs.WendyIdentity],
	expected *certs.WendyIdentity,
	firstContact bool,
	mismatch *atomic.Pointer[certs.IdentityMismatchError],
	pinMismatch *atomic.Pointer[devicepin.PinMismatchError],
) (*tls.Config, error) {
	return agentTLSConfig(address, certInfo, pins, observedOrg, observedIdentity, expected, firstContact, mismatch, pinMismatch, tlscache.ForTarget)
}

type cacheFactory func(string, []byte) *tlscache.Cache

func agentTLSConfig(
	address string,
	certInfo *config.CertificateInfo,
	pins certs.PinChecker,
	observedOrg *atomic.Int32,
	observedIdentity *atomic.Pointer[certs.WendyIdentity],
	expected *certs.WendyIdentity,
	firstContact bool,
	mismatch *atomic.Pointer[certs.IdentityMismatchError],
	pinMismatch *atomic.Pointer[devicepin.PinMismatchError],
	cacheFor cacheFactory,
) (*tls.Config, error) {
	// Present normalized issuers so the agent can validate an operator signed
	// by a sibling authority under its trusted tenant CA.
	keyPEM, err := certInfo.PrivateKeyPEM()
	if err != nil {
		return nil, fmt.Errorf("loading client key: %w", err)
	}
	cert, err := certs.TLSKeyPair(certInfo.PemCertificate, certInfo.PemCertificateChain, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("loading TLS cert: %w", err)
	}
	verifyConn, err := certs.BuildServerVerifyConnection(certs.ServerVerifyOpts{
		ChainPEM:                 certInfo.PemCertificateChain,
		ExpectedOrgID:            int32(certInfo.OrganizationID),
		PinStore:                 pins,
		ExpectedIdentity:         expected,
		FirstContact:             firstContact,
		OnServerIdentity:         observedOrgSink(observedOrg),
		OnVerifiedServerIdentity: verifiedIdentitySink(observedIdentity),
	})
	if err != nil {
		return nil, fmt.Errorf("building TLS verifier: %w", err)
	}
	// Record a typed ExpectedIdentity rejection before any other wrap. gRPC's
	// lazy dial mangles a VerifyConnection error into the first RPC's status,
	// so the dial ladder needs this captured here rather than parsed out of
	// that mangled error later. Placed closest to the verifier returned by
	// BuildServerVerifyConnection — ahead of the WENDY_TLS_DEBUG and
	// SetResumed wraps below — so it observes that verifier's own return
	// value, not one a later wrap may have transformed.
	sink := identityMismatchSink(mismatch)
	// The SPKI store's rejection needs capturing here for the same reason and at
	// the same point: it is raised inside VerifyConnection (step 3 of
	// BuildServerVerifyConnection), and by the time the dial ladder sees it, it
	// is a gRPC status string with the store's message buried in it. Without
	// this the CLI could only recognise it by matching that text.
	pinSink := pinMismatchSink(pinMismatch)
	verifyConnBase := verifyConn
	verifyConn = func(cs tls.ConnectionState) error {
		err := verifyConnBase(cs)
		var im *certs.IdentityMismatchError
		if errors.As(err, &im) {
			sink(im)
		}
		var pm *devicepin.PinMismatchError
		if errors.As(err, &pm) {
			pinSink(pm)
		}
		return err
	}
	if os.Getenv("WENDY_TLS_DEBUG") != "" {
		inner := verifyConn
		verifyConn = func(cs tls.ConnectionState) error {
			fmt.Fprintf(tlsDebugWriter, "[tls-debug] %s resumed=%v\n", address, cs.DidResume)
			return inner(cs)
		}
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		GetClientCertificate: func(request *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			// This connection has one explicitly selected operator identity.
			// Older agents advertise incomplete issuer hints. Those hints are
			// for certificate selection, not trust; both peers still verify
			// the full chain and the device identity remains pinned.
			supported := *request
			supported.AcceptableCAs = nil
			if err := supported.SupportsCertificate(&cert); err != nil {
				return nil, fmt.Errorf("device cannot use the operator certificate: %w", err)
			}
			return &cert, nil
		},
		InsecureSkipVerify: true, //nolint:gosec — hostname bypass only; VerifyConnection validates server cert against Wendy PKI
		MinVersion:         tls.VersionTLS12,
	}
	// Session resumption: nil means caching is disabled — leaving the field
	// unset is required then, because a typed-nil *Cache in the interface
	// would panic inside crypto/tls.
	var cache *tlscache.Cache
	if cacheFor != nil {
		cache = cacheFor(address, cert.Certificate[0])
	}
	if cache != nil {
		tlsCfg.ClientSessionCache = cache
	}
	// Always-on wrapper — not gated behind WENDY_TLS_DEBUG, which only nests
	// as an inner logging layer above (verifyConn already includes it when
	// set). Records THIS connection's resumption outcome on every handshake
	// (not just resumed ones), before delegating to the inner verifier, so a
	// subsequent Put for the fresh ticket Go issues even on a resumed
	// connection does not overwrite the ticket from the last full handshake
	// (see tlscache.Cache.SetResumed's doc — without this, clients would
	// chain tickets forever and never re-run the full ML-DSA verification).
	// Calling SetResumed unconditionally (rather than only when DidResume is
	// true) matters because a single *Cache is reused by a grpc.ClientConn
	// across its internal reconnect handshakes: a later legitimate FULL
	// handshake on that same connection must clear a stale resumed=true from
	// an earlier handshake, or its fresh ticket would never persist.
	// VerifyConnection runs synchronously inside the handshake, strictly
	// BEFORE crypto/tls processes the server's post-handshake
	// NewSessionTicket message (that happens lazily on a later Read), and
	// gRPC dials/handshakes a ClientConn's transports sequentially, so
	// marking always happens-before the Put it needs to affect for that
	// handshake — no race between the two.
	innerVerify := verifyConn
	tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if cache != nil {
			cache.SetResumed(cs.DidResume)
		}
		return innerVerify(cs)
	}
	return tlsCfg, nil
}

// ConnectWithTLSAndPins cannot infer the intended device from certificate-key
// pins, which are keyed by the identity presented by the peer.
// Deprecated: use ConnectWithTLSExpecting with a trusted device binding.
func ConnectWithTLSAndPins(ctx context.Context, address string, certInfo *config.CertificateInfo, pins certs.PinChecker) (*AgentConnection, error) {
	return ConnectWithTLSExpecting(ctx, address, certInfo, pins, nil)
}

// ConnectWithTLSExpecting is ConnectWithTLSAndPins with a required peer
// identity. A nil expected fails closed; use a trusted enrollment or inventory
// binding for first contact, including on legacy org/asset connections.
//
// extraOpts extends the standard dial options for callers whose channel has
// different lifetime needs than a per-command connection — today the session
// broker, which must pin its retained transport open (grpc.WithIdleTimeout(0))
// because for it a teardown-and-redial is a trust event, not a transparency.
func ConnectWithTLSExpecting(ctx context.Context, address string, certInfo *config.CertificateInfo, pins certs.PinChecker, expected *certs.WendyIdentity, extraOpts ...grpc.DialOption) (*AgentConnection, error) {
	return connectWithTLS(ctx, address, certInfo, pins, expected, false, tlscache.ForTarget, extraOpts...)
}

// ConnectWithTLSFirstContact connects to a device this CLI has no saved
// identity for. The device's certificate is still verified against the trust
// roots in certInfo's chain, must name a Wendy device, and is checked against
// pins; only the comparison with a saved identity is missing. The device
// decides whether it accepts certInfo. The connection is marked NoSavedIdentity.
func ConnectWithTLSFirstContact(ctx context.Context, address string, certInfo *config.CertificateInfo, pins certs.PinChecker) (*AgentConnection, error) {
	conn, err := connectWithTLS(ctx, address, certInfo, pins, nil, true, tlscache.ForTarget)
	if conn != nil {
		conn.NoSavedIdentity = true
	}
	return conn, err
}

// ConnectIsolated verifies an enrolled agent without consulting the host's
// persistent ticket store. Use this for application-owned credentials.
func ConnectIsolated(ctx context.Context, address string, certInfo *config.CertificateInfo, expected *certs.WendyIdentity, opts ...grpc.DialOption) (*AgentConnection, error) {
	if expected == nil {
		return nil, fmt.Errorf("an enrolled device identity is required")
	}
	return connectWithTLS(ctx, address, certInfo, nil, expected, false, nil, opts...)
}

func connectWithTLS(ctx context.Context, address string, certInfo *config.CertificateInfo, pins certs.PinChecker, expected *certs.WendyIdentity, firstContact bool, cacheFor cacheFactory, extraOpts ...grpc.DialOption) (*AgentConnection, error) {
	observedOrg := new(atomic.Int32)
	observedIdentity := new(atomic.Pointer[certs.WendyIdentity])
	mismatch := new(atomic.Pointer[certs.IdentityMismatchError])
	pinMismatch := new(atomic.Pointer[devicepin.PinMismatchError])
	tlsCfg, err := agentTLSConfig(address, certInfo, pins, observedOrg, observedIdentity, expected, firstContact, mismatch, pinMismatch, cacheFor)
	if err != nil {
		return nil, err
	}
	observedTenant := new(atomic.Pointer[string])
	tlsCfg.VerifyConnection = observeServerTenant(observedTenant, tlsCfg.VerifyConnection)

	transport, err := newIssuerTransport(tlsCfg, certInfo.PemCertificateChain)
	if err != nil {
		return nil, err
	}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(transport),
		grpc.WithInitialWindowSize(grpcInitialStreamWindow),
		grpc.WithInitialConnWindowSize(grpcInitialConnWindow),
		grpc.WithReadBufferSize(grpcReadBufferSize),
		grpc.WithWriteBufferSize(grpcWriteBufferSize),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                grpcKeepaliveTime,
			Timeout:             grpcKeepaliveTimeout,
			PermitWithoutStream: false,
		}),
	}
	dialOpts, tcpDial := agentTCPDialOptions(address)
	opts = append(opts, dialOpts...)
	conn, err := grpc.NewClient(grpcTarget(address), append(opts, extraOpts...)...)
	if err != nil {
		return nil, fmt.Errorf("connecting to agent at %s with TLS: %w", address, err)
	}

	ac := newAgentConnection(conn)
	ac.Host = hostFromAddress(address)
	ac.Addr = address
	ac.IsMTLS = true
	ac.CertInfo = certInfo
	ac.observedServerOrg = observedOrg
	ac.observedServerTenant = observedTenant
	ac.observedServerIdentity = observedIdentity
	ac.identityMismatch = mismatch
	ac.pinMismatch = pinMismatch
	ac.tcpDial = tcpDial
	return ac, nil
}

// SecureTunnel runs the agent mTLS client handshake over conn, a relay byte
// stream, with the certificate and expected-identity checks of an agent
// connection. target keys the TLS session cache.
func SecureTunnel(ctx context.Context, conn net.Conn, target string, certInfo *config.CertificateInfo, expected *certs.WendyIdentity) (net.Conn, error) {
	tlsCfg, err := newAgentTLSConfig(target, certInfo, nil, new(atomic.Int32), new(atomic.Pointer[certs.WendyIdentity]), expected, false, new(atomic.Pointer[certs.IdentityMismatchError]), new(atomic.Pointer[devicepin.PinMismatchError]))
	if err != nil {
		return nil, err
	}
	transport, err := newIssuerTransport(tlsCfg, certInfo.PemCertificateChain)
	if err != nil {
		return nil, err
	}
	secured, _, err := transport.ClientHandshake(ctx, target, conn)
	return secured, err
}

// UnverifiedPlaintext reports a plaintext connection to an unenrolled device
// that nothing authenticated (see NoSavedIdentity). Secrets such as Wi-Fi
// passwords need the user's consent before they go over it.
func (c *AgentConnection) UnverifiedPlaintext() bool {
	return c != nil && c.NoSavedIdentity && !c.IsMTLS
}

// grpcTarget converts a host:port address into a gRPC target string.
// IPv6 link-local addresses contain a zone ID with a bare "%" (e.g.
// [fe80::1%en0]:50051). grpc.NewClient parses the target as a URL, where
// "%" starts a percent-encoding sequence — "%en" is invalid hex and fails.
// We use the passthrough scheme with url.URL which correctly escapes the
// zone "%" to "%25". The passthrough resolver decodes it back to the
// original zone ID before passing it to the dialer.
//
// The address MUST be bracketed for IPv6 (e.g. [fe80::1%en0]:50051).
// As a safety net, if an unbracketed IPv6 address is received, we add
// brackets before constructing the URL so the host is unambiguous.
func grpcTarget(address string) string {
	if !strings.Contains(address, "%") {
		return address
	}

	// Ensure IPv6 address is properly bracketed. net.SplitHostPort
	// handles [host]:port but fails for bare IPv6 like
	// fe80::1%en0:50051 where the colons are ambiguous.
	if _, _, err := net.SplitHostPort(address); err != nil && !strings.HasPrefix(address, "[") {
		// Zone IDs (interface names) never contain colons, so the
		// port follows the last ":".
		if i := strings.LastIndex(address, ":"); i > 0 {
			host, port := address[:i], address[i+1:]
			address = net.JoinHostPort(host, port)
		}
	}

	u := &url.URL{Scheme: "passthrough", Path: "/" + address}
	return u.String()
}

// hostFromAddress extracts the hostname/IP from a host:port address string.
// Handles IPv6 addresses like [::1]:50051.
func hostFromAddress(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	return host
}

// AddCloser assigns a local helper to this connection's lifetime. Parallel
// service hooks can register forwards without racing shutdown. A late helper
// is closed immediately and false is returned.
func (c *AgentConnection) AddCloser(closer io.Closer) bool {
	if closer == nil {
		return true
	}
	if c == nil {
		_ = closer.Close()
		return false
	}
	c.extraMu.Lock()
	if c.extraClosed {
		c.extraMu.Unlock()
		_ = closer.Close()
		return false
	}
	c.ExtraClosers = append(c.ExtraClosers, closer)
	c.extraMu.Unlock()
	return true
}

// Close closes the underlying gRPC connection.
//
// Safe on a nil receiver: callers defer Close on a connection variable that a
// later reconnect may set back to nil, and a failed reconnect must surface its
// own error rather than a panic from the deferred cleanup.
func (c *AgentConnection) Close() error {
	if c == nil {
		return nil
	}
	c.extraMu.Lock()
	if c.extraClosed {
		c.extraMu.Unlock()
		return nil
	}
	c.extraClosed = true
	closers := c.ExtraClosers
	c.ExtraClosers = nil
	c.extraMu.Unlock()
	var errs []error
	if c.release != nil {
		errs = append(errs, c.release())
	} else if c.Conn != nil {
		errs = append(errs, c.Conn.Close())
	}
	for _, closer := range closers {
		if closer != nil {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}

// ObservedServerOrg returns the org ID observed in the device's server
// certificate during the TLS handshake, or (0, false) if none was observed
// (plaintext connection, cert without a Wendy identity, or a handshake that
// never reached the server certificate). Safe to call after the first RPC.
// The value comes from the peer's leaf certificate SAN and is NOT validated
// against any trust chain by this accessor; it is for diagnostic display only
// and must never be used for an authorization or trust decision.
func (c *AgentConnection) ObservedServerOrg() (int32, bool) {
	if c.observedServerOrg == nil {
		return 0, false
	}
	v := c.observedServerOrg.Load()
	return v, v != 0
}

// observeServerTenant records the pki-core tenant the peer's leaf certificate
// names, then runs verify. It records before verification, like the org sink:
// a device that refuses this CLI's certificate has still said which tenant it
// belongs to, and that is what tells an expired login apart from a wrong clock.
func observeServerTenant(dst *atomic.Pointer[string], verify func(tls.ConnectionState) error) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) > 0 {
			if id, ok, err := certs.IdentityFromCert(cs.PeerCertificates[0]); ok && err == nil && id.TenantUUID != "" {
				tenant := id.TenantUUID
				dst.Store(&tenant)
			}
		}
		if verify == nil {
			return nil
		}
		return verify(cs)
	}
}

// ObservedServerTenant returns the pki-core tenant UUID named by the device's
// server certificate during the TLS handshake, or ("", false) when none was
// observed. Like ObservedServerOrg it is unverified and for diagnostics only:
// it must never decide whom to trust.
func (c *AgentConnection) ObservedServerTenant() (string, bool) {
	if c == nil || c.observedServerTenant == nil {
		return "", false
	}
	tenant := c.observedServerTenant.Load()
	if tenant == nil || *tenant == "" {
		return "", false
	}
	return *tenant, true
}

// ObservedServerIdentity returns the device's Wendy identity (org + entity, the
// entity being "asset:<assetID>" for an agent) taken from a server certificate
// this connection VERIFIED — chain-checked against the CLI's CA and matched to
// the expected org. Returns (zero, false) for plaintext connections, certs
// carrying no Wendy identity, and handshakes that never completed.
//
// Unlike ObservedServerOrg — captured pre-verification and therefore only safe
// for diagnostics — this identity is what the peer proved, so it is the value
// device pinning compares against (see enforceDevicePin).
func (c *AgentConnection) ObservedServerIdentity() (certs.WendyIdentity, bool) {
	if c.observedServerIdentity == nil {
		return certs.WendyIdentity{}, false
	}
	id := c.observedServerIdentity.Load()
	if id == nil {
		return certs.WendyIdentity{}, false
	}
	return *id, true
}

// IdentityMismatch reports the ExpectedIdentity rejection this connection hit,
// if any. It is the ladder's signal that the *device* is wrong — as opposed to
// our certificate being wrong — and therefore that retrying with other certs or
// other ports is pointless.
func (c *AgentConnection) IdentityMismatch() (*certs.IdentityMismatchError, bool) {
	if c.identityMismatch == nil {
		return nil, false
	}
	e := c.identityMismatch.Load()
	return e, e != nil
}

// PinMismatch reports the SPKI pin-store rejection this connection hit, if any.
// Like IdentityMismatch it tells the ladder that the peer is the problem — the
// key behind a device's asset identity changed — so no other certificate or
// port can help, and the message the user needs is the one naming
// `wendy device unpin`, not gRPC's handshake wrapper.
func (c *AgentConnection) PinMismatch() (*devicepin.PinMismatchError, bool) {
	if c.pinMismatch == nil {
		return nil, false
	}
	e := c.pinMismatch.Load()
	return e, e != nil
}

func newAgentConnection(conn *grpc.ClientConn) *AgentConnection {
	return &AgentConnection{
		Conn:                 conn,
		identityMismatch:     new(atomic.Pointer[certs.IdentityMismatchError]),
		pinMismatch:          new(atomic.Pointer[devicepin.PinMismatchError]),
		AgentService:         agentpb.NewWendyAgentServiceClient(conn),
		ContainerService:     agentpb.NewWendyContainerServiceClient(conn),
		ShellService:         agentpb.NewWendyShellServiceClient(conn),
		AudioService:         agentpb.NewWendyAudioServiceClient(conn),
		AudioServiceV2:       agentpbv2.NewWendyAudioServiceClient(conn),
		VideoService:         agentpb.NewWendyVideoServiceClient(conn),
		ProvisioningService:  agentpb.NewWendyProvisioningServiceClient(conn),
		TelemetryService:     agentpb.NewWendyTelemetryServiceClient(conn),
		FileSyncService:      agentpb.NewWendyFileSyncServiceClient(conn),
		TimeSyncService:      agentpbv2.NewWendyTimeSyncServiceClient(conn),
		BuildService:         agentpbv2.NewWendyBuildServiceClient(conn),
		SensorPairingService: agentpbv2.NewWendySensorPairingServiceClient(conn),
		UnitreeService:       agentpbv2.NewWendyUnitreeServiceClient(conn),
		RobotArmService:      agentpbv2.NewWendyRobotArmServiceClient(conn),
		DriverService:        agentpbv2.NewWendyDriverServiceClient(conn),
		McuService:           agentpbv2.NewWendyArduinoMcuServiceClient(conn),
		DataService:          agentpbv2.NewDataServiceClient(conn),

		CalibratedFrameService: agentpbv2.NewWendyCalibratedFrameServiceClient(conn),
	}
}

func NewFromConn(conn *grpc.ClientConn) *AgentConnection {
	return newAgentConnection(conn)
}

// linkLocalDialFn is a seam over linklocal.Dial for tests.
var linkLocalDialFn = linklocal.Dial

// linkLocalDialOpts sends IPv4 link-local targets through linklocal.Dial; other
// targets keep gRPC's default dialer and its proxy support.
func linkLocalDialOpts(address string) []grpc.DialOption {
	if host, _, err := net.SplitHostPort(address); err != nil || !linklocal.IsIPv4LinkLocal(host) {
		return nil
	}
	return []grpc.DialOption{grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		return linkLocalDialFn(ctx, addr)
	})}
}
