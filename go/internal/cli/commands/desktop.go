package commands

// The native desktop links this adapter, keeping discovery, authentication,
// certificate verification and cloud transport identical to the CLI.
import (
	"context"
	"errors"
	"github.com/wendylabsinc/wendy/go/internal/shared/savedaccount"

	"io"
	"os"
	"runtime"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/cli/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// DesktopPinRecovery returns the exact target of the CLI's unpin advice. Never
// infer a trust-reset action from an arbitrary connection error's text.
func DesktopPinRecovery(err error) string {
	var refusal *deviceIdentityRefusalError
	if !errors.As(err, &refusal) {
		return ""
	}
	var mismatch *devicepin.PinMismatchError
	if errors.As(err, &mismatch) {
		return mismatch.Key
	}
	if refusal.diagnostic != nil {
		return refusal.diagnostic.hostname
	}
	return ""
}

// DesktopUnpin uses the same store clearing and broker invalidation as the CLI.
func DesktopUnpin(target string) error {
	if strings.TrimSpace(target) == "" {
		return errors.New("missing saved identity target")
	}
	cmd := newDeviceUnpinCmd()
	cmd.SetOut(io.Discard)
	return cmd.RunE(cmd, []string{target})
}

type DesktopDevice = discovery.Target

// InitializeDesktop must run once, before any other desktop operation.
func InitializeDesktop(cliPath string) error {
	if runtime.GOOS == "ios" || runtime.GOOS == "android" {
		sessionbroker.EnableEmbeddedHost()
		jsonOutput = true
		return nil
	}
	info, err := os.Stat(cliPath)
	if err != nil {
		return err
	}
	if info.IsDir() || info.Mode()&0111 == 0 {
		return errors.New("bundled Wendy CLI is not executable")
	}
	sessionbroker.HelperExecutable = func() (string, error) { return cliPath, nil }
	// Finder launches without the user's shell PATH. Keep explicit entries first,
	// then allow the macOS app to find Homebrew's QEMU and its firmware tools.
	if runtime.GOOS == "darwin" {
		path := os.Getenv("PATH")
		for _, directory := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
			if !strings.Contains(":"+path+":", ":"+directory+":") {
				path += ":" + directory
			}
		}
		if err := os.Setenv("PATH", path); err != nil {
			return err
		}
	}
	jsonOutput = true
	return nil
}

// desktopNearbyStreamOptions is the LAN scan behind Nearby. Nearby ids key on
// the advertised identity, so a proof one refresh makes and the next misses
// must not change them: the probe's proven identity is left out.
func desktopNearbyStreamOptions(ctx context.Context) discovery.StreamOptions {
	options := cliLANStreamOptions(ctx)
	probe := options.Prober
	options.Prober = func(ctx context.Context, dev models.LANDevice) (models.LANDevice, error) {
		got, err := probe(ctx, dev)
		got.PrincipalURI, got.TenantUUID = "", ""
		return got, err
	}
	return options
}

func DesktopNearby(ctx context.Context) ([]DesktopDevice, error) {
	options := desktopNearbyStreamOptions(ctx)
	options.Supplemental = meshDiscoveryStream
	if runtime.GOOS == "ios" || runtime.GOOS == "android" {
		options.Supplemental = mobileMeshDiscoveryStream
	}
	return discovery.CollectTargets(ctx, options, (&providers.MicroWendyProvider{}).DiscoverDevices, func(probe context.Context) []DesktopDevice {
		snapshot, err := sessionbroker.ReadOperatorDirectory(probe)
		if err != nil {
			return nil
		}
		return DesktopMeshDevices(snapshot)
	})
}

func DesktopCloud(ctx context.Context) ([]DesktopDevice, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	auth, err := config.ResolveAuth(cfg, "", nil)
	if err != nil {
		return nil, err
	}
	devices, err := fetchCloudDiscoveryDevices(ctx, auth, true)
	if err != nil {
		return nil, err
	}
	result := make([]DesktopDevice, 0, len(devices))
	for _, d := range devices {
		selector, err := cloudDiscoverySelector(auth, d)
		if err != nil {
			return nil, err
		}
		result = append(result, DesktopDevice{ID: selector, Name: d.GetName(), Selector: selector, Transport: "Cloud", Address: d.GetIpAddress(), Lite: d.isLite()})
	}
	return result, nil
}

func DesktopConnect(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	if strings.TrimSpace(selector) == "" {
		return nil, errors.New("choose a device")
	}
	if os.Getenv("WENDY_AGENT_SOCKET") == "" && desktopPinnedLAN(ctx, selector) {
		return DesktopConnectSecureLAN(ctx, mcpStartupAddress(selector))
	}
	return connectMCPDevice(ctx, selector)
}

type cloudTunnelOnlyKey struct{}

// DesktopConnectTunnel is DesktopConnect for VPN flows and their probes. A
// flow needs the device's TCP ports through RegistryDialer, which only the
// Cloud tunnel provides, so a Cloud device stays on its tunnel even when it
// is also on the LAN. The connection is the caller's own, never a shared one.
func DesktopConnectTunnel(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return DesktopConnect(context.WithValue(ctx, cloudTunnelOnlyKey{}, true), selector)
}

func cloudTunnelOnly(ctx context.Context) bool {
	only, _ := ctx.Value(cloudTunnelOnlyKey{}).(bool)
	return only
}

// DesktopRecordingConnect uses only the mobile app's current Cloud identity.
// A background library scan must not select a different saved login or start
// certificate recovery simply because its selector names the same tenant.
func DesktopRecordingConnect(ctx context.Context, selector string, secureLAN bool) (*grpcclient.AgentConnection, error) {
	if _, simulator, _ := simulatorName(selector); simulator {
		return nil, errors.New("choose a reachable WendyOS device")
	}
	if secureLAN {
		return DesktopConnectSecureLAN(ctx, selector)
	}
	target, cloud, err := parseCloudDeviceSelector(selector)
	if err != nil {
		return nil, err
	}
	if !cloud {
		return DesktopConnect(ctx, selector)
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	auth, err := config.ResolveAuth(cfg, "", nil)
	if err != nil {
		return nil, err
	}
	return agentroute.Recording(ctx, auth, cloudsession.Selector(target), desktopExistingCloudConnection, func(ctx context.Context, account *config.AuthConfig, id string) (*grpcclient.AgentConnection, error) {
		devices, err := listCloudDiscoveryDevices(ctx, account, true)
		if err != nil {
			return nil, err
		}
		for _, d := range devices {
			if d.key == id {
				return d.connect(ctx, account, os.Getenv("WENDY_BROKER_URL"))
			}
		}
		return nil, errors.New("this recording device is offline or unavailable")
	})
}

type desktopLoginURLKey struct{}

// DesktopLogin uses the CLI's OIDC/PKCE login, reporting the browser URL to UI.
func DesktopLogin(ctx context.Context, development bool, openURL func(string)) error {
	ctx = context.WithValue(ctx, desktopLoginURLKey{}, openURL)
	cmd := newAuthLoginCmd()
	args := []string{}
	if development {
		args = append(args, "--development")
	}
	cmd.SetArgs(args)
	return cmd.ExecuteContext(ctx)
}

// DesktopConnectSecureLAN dials an advertised enrolled agent using only the
// current app account. An mDNS advertisement can require stronger transport,
// but never establishes trust in the peer or overrides the saved pin.
func DesktopConnectSecureLAN(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	auth, err := agentroute.EnrolledAccount(ctx, cfg, func(auth *config.AuthConfig) bool { return savedaccount.Describe(*auth).State == 1 }, prepareDefaultCloudCertificate)
	if err != nil {
		return nil, err
	}
	target := newDialTarget(pinKeyForAddr(selector), selector)
	target.RequiresMTLS = true
	key := "lan:" + selector
	if target.Expected != nil {
		key = target.Expected.IdentityKey()
	}
	return desktopSessionConnection(ctx, auth, key, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		// A shared channel needs no repeat DNS lookup. Only its creator resolves.
		target.Candidates = resolveAddrCandidates(ctx, selector)
		if len(target.Candidates) > 0 {
			target.Addr = target.Candidates[0]
		}
		conn, _, err := dialAgentLadderWithCerts(ctx, target, auth.Certificates)
		return conn, err
	})
}
