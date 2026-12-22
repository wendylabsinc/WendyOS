package commands

import (
	"context"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudroster"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/deviceconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"

	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

type cloudDeviceSelector cloudsession.Selector

func (s cloudDeviceSelector) String() string { return cloudsession.Selector(s).String() }

func cloudAssetSelector(auth *config.AuthConfig, asset *cloudpb.Asset) (string, error) {
	return cloudroster.LegacySelector(auth, asset)
}

func cloudDiscoverySelector(auth *config.AuthConfig, device cloudDiscoveryDevice) (string, error) {
	if device.legacy != nil {
		return cloudAssetSelector(auth, device.legacy)
	}
	return accountops.AssetSelector(auth, device.v2)
}

func parseCloudDeviceSelector(value string) (cloudDeviceSelector, bool, error) {
	selector, matched, err := cloudsession.ParseSelector(value)
	return cloudDeviceSelector(selector), matched, err
}

func cloudAuthInOrganization(auth *config.AuthConfig, endpoint string, orgID int32, tenant string) bool {
	return cloudsession.InOrganization(auth, endpoint, orgID, tenant)
}

func (s cloudDeviceSelector) matches(auth *config.AuthConfig) bool {
	return cloudsession.Selector(s).Matches(auth)
}

func (s cloudDeviceSelector) auth(cfg *config.Config) (*config.AuthConfig, error) {
	return cloudsession.Selector(s).Auth(cfg)
}

var fetchDefaultCloudAssetsFn = fetchCloudAssets
var connectDefaultCloudAssetFn = connectCloudAsset
var fetchDefaultCloudAssetsV2Fn = fetchCloudAssetsV2
var connectDefaultCloudAssetV2Fn = connectCloudAssetV2
var refreshDefaultCloudCertificateFn = refreshCertsForAuth

func prepareDefaultCloudCertificate(ctx context.Context, auth *config.AuthConfig) error {
	return cloudaccess.PrepareCertificate(ctx, auth, ensureFreshCertificateFn, reissueCurrentCertificate, func(err error) {
		if err != nil {
			if auth.OAuthIssuer == "" {
				reportStaleCertificate(err)
			} else {
				plainNotice("Certificate replacement failed; using the still-valid certificate: %v", err)
			}
		}
	})
}

func connectCloudDeviceSelector(ctx context.Context, selector cloudDeviceSelector) (*SelectedDevice, error) {
	resolver := cloudconnect.Resolver{
		Prepare: prepareDefaultCloudCertificate,
		Browse:  startCloudLANBrowse,
		Online: func(ctx context.Context, auth *config.AuthConfig) (cloudroster.Roster, error) {
			if selector.TenantUUID != "" {
				assets, err := fetchDefaultCloudAssetsV2Fn(ctx, auth, true)
				return cloudroster.Roster{V2: assets}, err
			}
			assets, err := fetchDefaultCloudAssetsFn(ctx, auth)
			return cloudroster.Roster{Legacy: assets}, err
		},
		Dial: func(ctx context.Context, auth *config.AuthConfig, asset cloudtransport.Asset, broker string) (*grpcclient.AgentConnection, error) {
			if asset.V2 != nil {
				return connectDefaultCloudAssetV2Fn(ctx, auth, asset.V2, broker)
			}
			return connectDefaultCloudAssetFn(ctx, auth, asset.Legacy, broker)
		},
		Miss: explainCloudMiss,
	}
	route, err := resolver.Connect(ctx, cloudsession.Selector(selector))
	return fromRoute(route), err
}

func explainCloudMiss(ctx context.Context, auth *config.AuthConfig, selector cloudsession.Selector, online cloudroster.Roster) error {
	if selector.TenantUUID != "" {
		if err := explainCloudSelectorMissV2(ctx, auth, cloudDeviceSelector(selector), online.V2); err != nil {
			return err
		}
		return fmt.Errorf("cloud asset %s in tenant %s is offline or unavailable; choose another device with --device", selector.AssetUUID, config.OrganizationLabel(selector.Endpoint, selector.TenantUUID))
	}
	if err := explainCloudSelectorMissLegacy(ctx, auth, cloudDeviceSelector(selector), online.Legacy); err != nil {
		return err
	}
	return fmt.Errorf("cloud asset %d in organization %s is offline or unavailable; choose another device with --device", selector.AssetID, agentdial.OrgLabel(selector.Endpoint, selector.OrgID))
}

// Keep a narrow seam for front-door routing tests without starting a real VM
// or opening a cloud tunnel.
var connectCloudDeviceSelectorFn = connectCloudDeviceSelector

var resolveLiteBLESelector = providers.ResolveLiteBLESelector

var connectOperatorMeshSelector = sessionbroker.ConnectOperator
var describeOperatorMeshTarget = sessionbroker.DescribeOperatorTarget

func commandRoutes(suppressUpdate bool) deviceconnect.Routes[*SelectedDevice] {
	return deviceconnect.Routes[*SelectedDevice]{
		Private: func(ctx context.Context, device string) (*SelectedDevice, bool, error) {
			return connectPrivateDeviceAlias(ctx, device, suppressUpdate)
		},
		BLE: resolveLiteBLESelector,
		Lite: func(device string, external models.ExternalDevice) *SelectedDevice {
			return &SelectedDevice{External: &external, Provider: providers.ProviderForKey("wendy-lite"), Selector: device, PinKey: device}
		},
		Mesh: func(ctx context.Context, device string) (*SelectedDevice, error) {
			route, err := meshConnector().Target(ctx, device)
			return fromRoute(route), err
		},
		Cloud: func(ctx context.Context, selector cloudsession.Selector) (*SelectedDevice, error) {
			return connectCloudDeviceSelectorFn(ctx, cloudDeviceSelector(selector))
		},
		Simulator: func(ctx context.Context, name string) (*SelectedDevice, error) {
			return connectSimulatorChoiceFn(ctx, &simulatorChoice{Name: name}, suppressUpdate)
		},
		SimulatorError: markSimulatorUnavailable,
		Directory:      meshDirectoryRead,
		Reserved:       func(name string) bool { return providers.ProviderForKey(name) != nil },
	}
}

func connectNamedDeviceSelector(ctx context.Context, device string, suppressUpdate bool) (*SelectedDevice, bool, error) {
	return commandRoutes(suppressUpdate).Named(ctx, device)
}

// Used by the MCP connection adapter, which receives the selected identity as
// an argument rather than through the command's --device flag. Like the CLI's
// direct path, it refuses an all-digit device (WDY-3126) before the TLS dial —
// but, like connectToAgentInner's own numeric check, only when
// WENDY_AGENT_SOCKET is unset: that variable already routes connectWithAutoTLS
// straight to the local unix socket regardless of device, so device is
// vestigial in that mode and must not be validated as a hostname.
func connectMCPDevice(ctx context.Context, device string) (*grpcclient.AgentConnection, error) {
	conn, _, err := connectMCPDeviceScoped(ctx, device, false)
	return conn, err
}

// connectMCPWiFiDevice opens the per-call connection of the MCP Wi-Fi tools'
// device argument. Like the CLI's Wi-Fi commands, it also reaches an unbound
// device that reports NotProvisioned, which it reports as unverified.
func connectMCPWiFiDevice(ctx context.Context, device string) (*grpcclient.AgentConnection, bool, error) {
	return connectMCPDeviceScoped(ctx, device, true)
}

func connectMCPDeviceScoped(ctx context.Context, device string, wifiSetup bool) (*grpcclient.AgentConnection, bool, error) {
	// A simulator connection can build and deploy its managed robot runtime.
	// Reserve stdout for JSON-RPC throughout that work, including warm deploys
	// that skip the build and only emit an upload heartbeat.
	ctx = context.WithValue(ctx, detachedJSONRunKey{}, true)
	if os.Getenv("WENDY_AGENT_SOCKET") == "" {
		selected, matched, err := connectNamedDeviceSelector(robotRuntimePromptContext(ctx, true), device, true)
		if err != nil {
			return nil, false, err
		}
		if matched {
			conn, err := selectedAgent(selected)
			return conn, false, err
		}
		if err := rejectNumericDeviceName(device); err != nil {
			return nil, false, err
		}
		if wifiSetup {
			addr := mcpStartupAddress(device)
			target, handled, err := connectUnboundSetupTarget(withWiFiSetupSelection(ctx), cliDial.PinKeyForAddr(addr), addr)
			if handled {
				if err != nil {
					return nil, false, err
				}
				return target.Agent, target.unverifiedSetup, nil
			}
		}
	}
	// Dial a bare host as host:port, like the MCP server's startup device: that is
	// the form an mTLS device accepts here, and the target the run tool replays.
	conn, err := connectMCPDirectFn(ctx, mcpStartupAddress(device))
	return conn, false, err
}

var connectMCPDirectFn = connectWithAutoTLS
