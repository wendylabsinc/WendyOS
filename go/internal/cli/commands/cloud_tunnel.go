package commands

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshname"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/keepalive"
)

const maxCloudAssets = 10_000

// Cloud connection setup includes authorization, broker admission, end-to-end
// device TLS, and HTTP/2 startup. A borrowed BLE uplink can legitimately take
// longer than gRPC's default 20-second connection budget across these steps.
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
	tunneledKeepalivePing       = 5 * time.Minute
	tunneledKeepaliveACKTimeout = 1 * time.Minute
)

type closeFunc func()

func (f closeFunc) Close() error {
	f()
	return nil
}

// certXFCC is the identity header pair only legacy (urn:wendy) sessions send to
// the old cloud. A PKI-principal session gets none: the new cloud reads no
// identity header (WDY-2346); the old one is retired with the v1 cutover.
func certXFCC(cert config.CertificateInfo) string { return cloudsession.LegacyCertificateHeader(cert) }

func cloudContext(ctx context.Context, auth *config.AuthConfig) (context.Context, error) {
	return cloudsession.Context(ctx, auth, ensureOAuthAccessToken)
}

func connectToCloudAgent(ctx context.Context, cloudGRPC, deviceName, brokerURL string) (*grpcclient.AgentConnection, error) {
	auth, err := pickAuthEntry(cloudGRPC)
	if err != nil {
		return nil, err
	}

	return connectToCloudAgentWithAuthExpecting(ctx, auth, deviceName, brokerURL, nil)
}

// connectToCloudAgentWithAuthExpecting checks a saved identity before treating
// a Cloud name match as the same device (see connectToPinnedCloudName).
func connectToCloudAgentWithAuthExpecting(ctx context.Context, auth *config.AuthConfig, deviceName, brokerURL string, expected *certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
	ctx, cancelBrowse := startCloudLANBrowse(ctx)
	defer cancelBrowse()
	asset, err := pickCloudDiscoveryDevice(ctx, auth, deviceName, brokerURL)
	if err != nil {
		return nil, err
	}
	if err := verifyCloudPinnedIdentity(deviceName, expected, cloudDiscoveryIdentity(auth, asset)); err != nil {
		return nil, err
	}
	return asset.connect(ctx, auth, brokerURL)
}

func verifyCloudPinnedIdentity(deviceName string, expected *certs.WendyIdentity, actual certs.WendyIdentity) error {
	if expected == nil || expected.SameEntity(actual) {
		return nil
	}
	return refuseIdentity("Cloud device %q has identity %s, which does not match the identity saved for it (%s). Choose the device explicitly, or clear the saved identity with 'wendy device unpin' if it was re-enrolled.", deviceName, actual.IdentityKey(), expected.IdentityKey())
}

func cloudDiscoveryIdentity(auth *config.AuthConfig, asset cloudDiscoveryDevice) certs.WendyIdentity {
	cert := auth.Certificates[0]
	identity := certs.WendyIdentity{OrgID: int32(cert.OrganizationID), EntityType: certs.EntityAsset, EntityID: asset.key}
	if asset.v2 != nil {
		// Cloud routes by asset ID, but enrollment can bind that row to a
		// different PKI device name. Verify the operator-set binding, never
		// an identity learned from the peer. Older rows use their asset ID.
		if deviceName := asset.v2.GetPkiDeviceName(); deviceName != "" {
			identity.EntityID = deviceName
		}
		identity.TenantUUID = cert.TenantUUID()
		identity.Principal = certs.DeviceSPIFFEURI(identity.TenantUUID, identity.EntityID)
	}
	return identity
}

func connectCloudAsset(ctx context.Context, auth *config.AuthConfig, asset *cloudpb.Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	return connectCloudDiscoveryDevice(ctx, auth, cloudDiscoveryDevice{cloudAssetMetadata: asset, legacy: asset, key: fmt.Sprint(asset.GetId())}, brokerURL)
}

func connectCloudAssetV2(ctx context.Context, auth *config.AuthConfig, asset *cloudpbv2.Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	return connectCloudDiscoveryDevice(ctx, auth, cloudDiscoveryDevice{cloudAssetMetadata: asset, v2: asset, key: asset.GetId()}, brokerURL)
}

func connectCloudDiscoveryDevice(ctx context.Context, auth *config.AuthConfig, asset cloudDiscoveryDevice, brokerURL string) (*grpcclient.AgentConnection, error) {
	// Cloud selects the identity, not the transport. CLI commands also prefer
	// authenticated LAN; only native sessions retain and share the connection.
	if cloudTunnelOnly(ctx) {
		cliLogln("Connecting to %s via cloud tunnel...", asset.GetName())
		return cloudTunnelDial()(ctx, auth, asset, brokerURL)
	}
	if _, native := ctx.Value(tunnelContextKey{}).(*tunnelGeneration); native {
		expected := cloudDiscoveryIdentity(auth, asset)
		desktopRememberCloudTarget(ctx, auth, asset, expected.IdentityKey())
		return desktopSessionConnection(ctx, auth, expected.IdentityKey(), func(ctx context.Context) (*grpcclient.AgentConnection, error) {
			return desktopReconnectableCloudConnection(ctx, auth, asset, brokerURL)
		})
	}
	return connectCloudDevicePreferLAN(ctx, auth, asset, brokerURL)
}

type liveVideoKey struct{}

// withLiveVideo asks a Cloud tunnel dial for a connection that keeps live
// video current. The caller must check the agent for video recovery on that
// connection before streaming, and use DialStandard without it.
func withLiveVideo(ctx context.Context) context.Context {
	return context.WithValue(ctx, liveVideoKey{}, true)
}

// A native session shares its connection with transfers, which need the
// standard window.
func wantsLiveVideo(ctx context.Context) bool {
	live, _ := ctx.Value(liveVideoKey{}).(bool)
	_, shared := ctx.Value(tunnelContextKey{}).(*tunnelGeneration)
	return live && !shared
}

var errLiveVideoTransportEnded = errors.New("the live video connection ended")

func connectCloudDiscoveryTransport(ctx context.Context, auth *config.AuthConfig, asset cloudDiscoveryDevice, brokerURL string) (*grpcclient.AgentConnection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var brokerConn *grpc.ClientConn
	if asset.legacy != nil {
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
	features := new(cloudTCPFeatures)
	if asset.v2 != nil {
		features = cloudTCPFeaturesFor(ctx, auth, asset)
	}
	cert := auth.Certificates[0]
	live := wantsLiveVideo(ctx)
	var dialed atomic.Bool
	dialOpt := clouddefaults.TunnelDialer(func(tunnelCtx context.Context) (net.Conn, error) {
		if leafExpired([]config.CertificateInfo{cert}) {
			return nil, errHeldSignInExpired
		}
		// The viewer checks one transport for video recovery. A later one
		// could reach a restarted or rolled-back agent, so it never opens.
		if live && dialed.Swap(true) {
			return nil, errLiveVideoTransportEnded
		}
		// A new management transport may reach a restarted or rolled-back
		// agent. Keep a recent negative observation to throttle failed probes.
		if observed := features.Last.Load(); observed != nil && observed.HalfClose {
			features.Last.CompareAndSwap(observed, nil)
		}
		return asset.openTunnel(carryTunnelSession(tunnelCtx, ctx), brokerConn, auth, defaultAgentPort+1, cloudTCPFlow{})
	})

	expectedIdentity := cloudDiscoveryIdentity(auth, asset)
	options := []grpc.DialOption{
		dialOpt,
		grpc.WithChainUnaryInterceptor(features.ObserveVersion),
		grpc.WithReadBufferSize(256 * 1024),
		grpc.WithWriteBufferSize(256 * 1024),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                tunneledKeepalivePing,
			Timeout:             tunneledKeepaliveACKTimeout,
			PermitWithoutStream: true,
		}),
	}
	connect := grpcclient.ConnectWithTLSAdaptiveWindow
	if !live {
		// A pinned window lets the agent send this much before its Send
		// blocks. That suits transfers, but at camera bitrates it is many
		// seconds of video the agent can no longer skip.
		connect = grpcclient.ConnectWithTLSExpecting
		options = append(options, grpc.WithInitialWindowSize(8*1024*1024), grpc.WithInitialConnWindowSize(16*1024*1024))
	}
	agentConn, err := dialCloudAgentTransport(ctx, connect, cert, expectedIdentity, options...)
	if err != nil {
		return nil, fmt.Errorf("creating tunnelled gRPC connection: %w", err)
	}
	if live {
		agentConn.DialStandard = func(next context.Context) (*grpcclient.AgentConnection, error) {
			next = context.WithValue(carryTunnelSession(next, ctx), liveVideoKey{}, false)
			return connectCloudDiscoveryTransport(next, auth, asset, brokerURL)
		}
	}

	// The public connection address stays empty for Cloud routing; the
	// synthetic TLS cache target is internal to this connection.
	agentConn.Addr = ""
	agentConn.Host = asset.GetName()
	if asset.legacy != nil {
		agentConn.MeshHost = meshname.Device(asset.legacy.GetId())
	}
	agentConn.IsMTLS = true
	agentConn.IsCloudV2 = asset.v2 != nil
	if agentConn.IsCloudV2 && strings.TrimSpace(agentConn.Host) == "" {
		// Cloud names are optional; keep the pinned device identifiable in
		// upload and start-failure messages even without a display name.
		agentConn.Host = asset.key
	}
	agentConn.CertInfo = &cert
	agentConn.RegistryDialer = func(registryCtx context.Context, port int) (net.Conn, error) {
		var flow cloudTCPFlow
		if agentConn.IsCloudV2 && port != defaultAgentPort+1 {
			flow = features.Flow(registryCtx, agentConn.AgentService)
		}
		return asset.openTunnel(carryTunnelSession(registryCtx, ctx), brokerConn, auth, uint32(port), flow)
	}
	// Pin reconnect to this exact asset (by id) so a post-restart reconnect
	// can't drift to a different cloud device — the asset name may be empty or
	// ambiguous, and re-running device discovery while the agent is mid-restart
	// can match whichever other device happens to be reachable.
	agentConn.Reconnect = func(rctx context.Context) (*grpcclient.AgentConnection, error) {
		features.Last.Store(nil)
		// Rebuild mTLS with the login on disk, not the captured one.
		current, err := currentCloudLogin(rctx, auth)
		if err != nil {
			return nil, err
		}
		return asset.reconnect(carryTunnelSession(rctx, ctx), current, brokerURL)
	}
	if brokerConn != nil {
		agentConn.AddCloser(brokerConn)
	}
	cleanupBroker = false
	return agentConn, nil
}

func waitForCloudAgentRestart(ctx context.Context, auth *config.AuthConfig, asset *cloudpb.Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	return waitForCloudDeviceRestart(ctx, asset.GetName(), fmt.Sprint(asset.GetId()), func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		return connectCloudAsset(ctx, auth, asset, brokerURL)
	})
}

// cloudAgentRestartTimeout is how long waitForCloudDeviceRestart waits for an
// agent reached through Cloud to answer again after it restarts. It is longer
// than a LAN restart wait: the new agent process must first register its
// presence with the Cloud relay again, and only then can a new tunnel reach it.
const cloudAgentRestartTimeout = 60 * time.Second

const cloudAgentRestartProbeTimeout = 15 * time.Second

func waitForCloudDeviceRestart(ctx context.Context, name, id string, connect func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	ctx, cancel := context.WithTimeout(ctx, cloudAgentRestartTimeout)
	defer cancel()
	restartErr := func() error {
		return fmt.Errorf("timed out waiting for %s (id=%s) to restart", name, id)
	}
	// Give the agent a moment to begin shutdown.
	select {
	case <-time.After(time.Second):
	case <-ctx.Done():
		return nil, restartErr()
	}
	for {
		select {
		case <-ctx.Done():
			return nil, restartErr()
		default:
		}
		// connect only creates a lazy client, so the tunnel itself (Cloud
		// authorization, both sides joining the relay, the mTLS handshake) is
		// built inside the probe RPC. That takes 6-10 s when the device is on a
		// slow uplink, so the probe gets the whole attempt budget. A short
		// probe deadline cancels every attempt and reports a successful
		// restart as a timeout.
		attemptCtx, attemptCancel := context.WithTimeout(ctx, cloudAgentRestartProbeTimeout)
		conn, err := connect(attemptCtx)
		if err != nil {
			attemptCancel()
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return nil, restartErr()
			}
			continue
		}
		resp, probeErr := conn.AgentService.GetAgentVersion(attemptCtx, &agentpb.GetAgentVersionRequest{})
		attemptCancel()
		if probeErr == nil {
			conn.CacheAgentVersion(resp)
			return conn, nil
		}
		conn.Close()
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return nil, restartErr()
		}
	}
}

type agentTLSConnect func(context.Context, string, *config.CertificateInfo, certs.PinChecker, *certs.WendyIdentity, ...grpc.DialOption) (*grpcclient.AgentConnection, error)

// connectCloudAgentTransport uses the normal agent mTLS policy over the
// authorized relay byte stream. The cache target names the complete expected
// device identity rather than the shared tunnel label or a Cloud display name;
// the normal cache also binds the selected operator leaf certificate.
func connectCloudAgentTransport(ctx context.Context, cert config.CertificateInfo, expectedIdentity certs.WendyIdentity, options ...grpc.DialOption) (*grpcclient.AgentConnection, error) {
	return dialCloudAgentTransport(ctx, grpcclient.ConnectWithTLSExpecting, cert, expectedIdentity, options...)
}

func dialCloudAgentTransport(ctx context.Context, connect agentTLSConnect, cert config.CertificateInfo, expectedIdentity certs.WendyIdentity, options ...grpc.DialOption) (*grpcclient.AgentConnection, error) {
	target := fmt.Sprintf("passthrough:///cloud-agent-%x", sha256.Sum256([]byte(expectedIdentity.IdentityKey())))
	options = append(options, grpc.WithConnectParams(grpc.ConnectParams{
		Backoff: backoff.DefaultConfig, MinConnectTimeout: cloudAgentConnectTimeout,
	}))
	return connect(ctx, target, &cert, nil, &expectedIdentity, options...)
}

func openBrokerTunnel(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, assetID int32, remotePort uint32) (net.Conn, error) {
	cloudCtx, err := cloudContext(ctx, auth)
	if err != nil {
		return nil, err
	}
	return clouddefaults.OpenBrokerTunnel(cloudCtx, brokerConn, assetID, remotePort)
}

func (d cloudDiscoveryDevice) openTunnel(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, remotePort uint32, flow cloudTCPFlow) (net.Conn, error) {
	if d.legacy != nil {
		return openBrokerTunnel(ctx, brokerConn, auth, d.legacy.GetId(), remotePort)
	}
	service, err := cloudrelay.PortService("tcp", remotePort)
	if err != nil {
		return nil, err
	}
	return openAuthorizedTunnel(ctx, auth, d.key, service, flow)
}

func fetchCloudAssets(ctx context.Context, auth *config.AuthConfig) ([]*cloudpb.Asset, error) {
	assets, err := fetchCloudAssetsFiltered(ctx, auth, true)
	if err != nil {
		return nil, err
	}
	seedPinsFromAssetsBestEffort(auth, assets)
	return assets, nil
}

// errNoCloudDevicesEnrolled is the "no --device given, org has zero enrolled
// devices" miss. Kept as a plain sentinel error (not errCloudDeviceNotFound)
// because it isn't about one specific device by name; upgradeOfflineResolveErr
// still recognizes it via errors.Is to offer the "all N devices offline"
// upgrade when an offline-inclusive re-query finds devices after all.
var errNoCloudDevicesEnrolled = errors.New("no enrolled devices found for this org; enroll a device with 'wendy device enroll' first")

// errCloudDeviceNotFound is returned by resolveCloudAsset when deviceName
// was given (or the asset list was empty despite a name being given) but no
// matching device was found in the queried asset list. It is typed so
// upgradeOfflineResolveErr can distinguish "not found in this list" (which
// may just mean "found in the offline-inclusive list instead") from other
// resolveCloudAsset errors such as ambiguity, which should pass through
// unchanged.
type errCloudDeviceNotFound struct{ name string }

func (e *errCloudDeviceNotFound) Error() string {
	return fmt.Sprintf("no device named or with id %q found; run 'wendy cloud discover --json' to list ids", e.name)
}

func resolveCloudAsset(assets []*cloudpb.Asset, deviceName string) (*cloudpb.Asset, error) {
	if len(assets) == 0 {
		if deviceName != "" {
			return nil, &errCloudDeviceNotFound{name: deviceName}
		}
		return nil, errNoCloudDevicesEnrolled
	}
	if deviceName != "" {
		lower := strings.ToLower(deviceName)
		var matched *cloudpb.Asset
		for _, a := range assets {
			if strings.ToLower(a.GetName()) == lower {
				if matched != nil {
					return nil, commandErrorf(errDeviceAmbiguous, "multiple devices match %q; use a more specific name", deviceName)
				}
				matched = a
			}
		}
		if matched != nil {
			return matched, nil
		}
		// Numeric asset-id fallback: allows targeting unnamed devices.
		if id, err := strconv.Atoi(strings.TrimSpace(deviceName)); err == nil {
			for _, a := range assets {
				if a.GetId() == int32(id) {
					return a, nil
				}
			}
		}
		return nil, &errCloudDeviceNotFound{name: deviceName}
	}
	if len(assets) == 1 {
		return assets[0], nil
	}
	var b strings.Builder
	for i, a := range assets {
		if i > 0 {
			b.WriteString(", ")
		}
		name := a.GetName()
		if name == "" {
			name = "(unnamed)"
		}
		fmt.Fprintf(&b, "%d=%s", a.GetId(), name)
	}
	return nil, commandErrorf(errDeviceAmbiguous, "multiple cloud devices found; rerun with --device <id|name> (%s)", b.String())
}

// upgradeOfflineResolveErr re-checks a resolveCloudAsset miss against the
// full (offline-inclusive) asset list, so an enrolled device that merely had
// a heartbeat flap reads as "offline" rather than "nonexistent". fetchAll is
// injected (rather than calling fetchCloudAssetsFiltered directly) so this
// stays a pure function for testing; a fetchAll failure or a still-missing
// device both keep resolveErr unchanged. Errors that aren't a not-found miss
// (e.g. ambiguity) pass through without invoking fetchAll at all.
func upgradeOfflineResolveErr(resolveErr error, deviceName string, fetchAll func() ([]*cloudpb.Asset, error)) error {
	var notFound *errCloudDeviceNotFound
	switch {
	case errors.As(resolveErr, &notFound):
		allAssets, err := fetchAll()
		if err != nil {
			return resolveErr
		}
		if clouddefaults.FindAssetByNameOrID(allAssets, deviceName) == nil {
			return resolveErr
		}
		return cloudDeviceOfflineError(deviceName)
	case errors.Is(resolveErr, errNoCloudDevicesEnrolled):
		allAssets, err := fetchAll()
		if err != nil {
			return resolveErr
		}
		if len(allAssets) == 0 {
			return resolveErr
		}
		return cloudAllDevicesOfflineError(len(allAssets))
	default:
		return resolveErr
	}
}

// cloudOfflineListStep names the command that also lists offline devices.
const cloudOfflineListStep = "List all enrolled devices with 'wendy cloud discover --all --json'."

// cloudDeviceOfflineError says a device named in Cloud is enrolled but
// reported offline. Both Cloud generations report it with these words. What
// to do about it is attached as next steps, which JSON mode lists separately.
func cloudDeviceOfflineError(name string) error {
	return withNextSteps(commandErrorf(errDeviceOffline, "device %q is enrolled but currently reported offline", name),
		"Check the device's power and network connection, then retry.", cloudOfflineListStep)
}

// cloudAllDevicesOfflineError is cloudDeviceOfflineError for a command given
// no device, when every one of the count enrolled devices is reported offline.
func cloudAllDevicesOfflineError(count int) error {
	return withNextSteps(commandErrorf(errDeviceOffline, "all %d enrolled devices are currently reported offline", count),
		"Check their power and network connections, then retry.", cloudOfflineListStep)
}

func pickCloudDevice(ctx context.Context, auth *config.AuthConfig, deviceName, brokerURL string) (*cloudpb.Asset, error) {
	return pickCloudDeviceWithRelogin(ctx, auth, deviceName, brokerURL, true)
}

// pickCloudDeviceWithRelogin lists the org's cloud devices and lets the user
// pick one. When the cloud rejects the session as unauthenticated and allowRelogin
// is set, it offers to log in again (the spinner has already exited, so the
// terminal is free for the prompt) and retries once with the fresh credentials.
func pickCloudDeviceWithRelogin(ctx context.Context, auth *config.AuthConfig, deviceName, brokerURL string, allowRelogin bool) (*cloudpb.Asset, error) {
	return pickCloudDeviceMode(ctx, auth, deviceName, brokerURL, allowRelogin, false)
}

// forcePicker keeps HIL selection explicit even when just one device is online.
func pickCloudDeviceMode(ctx context.Context, auth *config.AuthConfig, deviceName, brokerURL string, allowRelogin, forcePicker bool) (*cloudpb.Asset, error) {
	if len(auth.Certificates) == 0 {
		return nil, fmt.Errorf("auth entry has no certificates; re-run 'wendy auth login'")
	}

	retryAfterRelogin := func(cause error) (*cloudpb.Asset, error, bool) {
		if !allowRelogin || !offerReloginOnUnauthenticated(ctx, auth, cause) {
			return nil, nil, false
		}
		fresh := reloadAuthEntry(auth)
		if fresh == nil {
			return nil, nil, false
		}
		asset, err := pickCloudDeviceMode(ctx, fresh, deviceName, brokerURL, false, forcePicker)
		return asset, err, true
	}

	var assets []*cloudpb.Asset
	if isInteractiveTerminal() {
		prog := tui.NewProgressProgram(tui.NewSpinner("Fetching devices from cloud..."))
		var fetchErr error
		go func() {
			assets, fetchErr = fetchCloudAssets(ctx, auth)
			prog.Send(tui.SpinnerDoneMsg{})
		}()
		finalModel, err := tui.RunProgram(prog)
		if err != nil {
			return nil, fmt.Errorf("spinner: %w", err)
		}
		if sm, ok := finalModel.(tui.SpinnerModel); ok && !sm.Done() {
			return nil, ErrUserCancelled
		}
		if fetchErr != nil {
			if asset, err, handled := retryAfterRelogin(fetchErr); handled {
				return asset, err
			}
			return nil, fetchErr
		}
	} else {
		var err error
		assets, err = fetchCloudAssets(ctx, auth)
		if err != nil {
			if asset, rerr, handled := retryAfterRelogin(err); handled {
				return asset, rerr
			}
			return nil, err
		}
	}

	return pickCloudDeviceFromRoster(ctx, auth, deviceName, brokerURL, assets, forcePicker)
}

func pickCloudDeviceFromRoster(ctx context.Context, auth *config.AuthConfig, deviceName, brokerURL string, assets []*cloudpb.Asset, forcePicker bool) (*cloudpb.Asset, error) {
	// When running interactively with no --device and multiple assets, skip
	// resolveCloudAsset (which now returns an enumerated error) and fall
	// straight through to the interactive picker.
	if isInteractiveTerminal() && deviceName == "" && (len(assets) > 1 || forcePicker) {
		// fall through to picker below
	} else {
		asset, err := resolveCloudAsset(assets, deviceName)
		if err != nil {
			// The miss may just mean the device is offline: fetchCloudAssets
			// above only queried online assets. Re-check against the full
			// (offline-inclusive) list before reporting the device nonexistent.
			// Bypasses fetchCloudAssets (not fetchCloudAssetsFiltered directly)
			// so this offline re-query doesn't re-run pin-seeding.
			return nil, upgradeOfflineResolveErr(err, deviceName, func() ([]*cloudpb.Asset, error) {
				return fetchCloudAssetsFiltered(ctx, auth, false)
			})
		}
		if asset != nil {
			// With no --device, resolveCloudAsset picks the org's only online
			// device without asking (the roster above is online-only). Say so,
			// rather than leaving the target implicit.
			if deviceName == "" {
				noteImplicitDevice(asset.GetName(), implicitSoleCloudDevice)
			}
			return asset, nil
		}
	}

	m := newCloudDiscoverModel(ctx, auth, brokerURL, false, true, assets)
	m.purpose = devicePickerPurposeFromContext(ctx)
	cm, err := runCloudDevicePicker(m)
	if err != nil {
		return nil, fmt.Errorf("device picker: %w", err)
	}
	if cm.quitting && cm.selected == nil {
		return nil, ErrUserCancelled
	}
	if cm.selected == nil {
		return nil, commandErrorf(errNoDevice, "no device selected")
	}
	return cm.selected, nil
}

var runCloudDevicePicker = func(m cloudDiscoverModel) (cloudDiscoverModel, error) {
	finalModel, err := tui.RunProgram(tea.NewProgram(m))
	if err != nil {
		return cloudDiscoverModel{}, err
	}
	return finalModel.(cloudDiscoverModel), nil
}

func boolPtr(b bool) *bool { return &b }

func int32Ptr(i int32) *int32 { return &i }

func dialCloudGRPC(auth *config.AuthConfig) (*grpc.ClientConn, error) {
	return cloudsession.Dial(auth, ensureOAuthAccessToken)
}
