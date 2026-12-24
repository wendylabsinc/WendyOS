package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

type cloudDeviceSelector cloudsession.Selector

func (s cloudDeviceSelector) String() string { return cloudsession.Selector(s).String() }

func cloudAssetSelector(auth *config.AuthConfig, asset *cloudpb.Asset) (string, error) {
	if auth == nil || auth.CloudGRPC == "" || cloudAuthOrgID(auth) <= 0 || asset.GetId() <= 0 {
		return "", fmt.Errorf("cloud selector requires a cloud endpoint, organization and asset ID")
	}
	key := (cloudDeviceSelector{Endpoint: auth.CloudGRPC, OrgID: cloudAuthOrgID(auth), AssetID: asset.GetId()}).String()
	_, _, err := parseCloudDeviceSelector(key)
	return key, err
}

func cloudDiscoverySelector(auth *config.AuthConfig, device cloudDiscoveryDevice) (string, error) {
	if device.legacy != nil {
		return cloudAssetSelector(auth, device.legacy)
	}
	if auth == nil || auth.CloudGRPC == "" || len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() == "" || device.v2.GetId() == "" {
		return "", fmt.Errorf("cloud selector requires a cloud endpoint, tenant and asset UUID")
	}
	key := (cloudDeviceSelector{Endpoint: auth.CloudGRPC, TenantUUID: auth.Certificates[0].TenantUUID(), AssetUUID: device.v2.GetId()}).String()
	_, _, err := parseCloudDeviceSelector(key)
	return key, err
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
	for i := range cfg.Auth {
		if s.matches(&cfg.Auth[i]) {
			return &cfg.Auth[i], nil
		}
	}
	return nil, s.missingAuth()
}

func (s cloudDeviceSelector) missingAuth() error {
	if s.TenantUUID != "" {
		return fmt.Errorf("no login for cloud %s tenant %s; log in to that tenant or choose another device", s.Endpoint, config.OrganizationLabel(s.Endpoint, s.TenantUUID))
	}
	return fmt.Errorf("no login for cloud %s organization %s; log in to that organization or choose another device", s.Endpoint, orgLabel(s.Endpoint, s.OrgID))
}

var fetchDefaultCloudAssetsFn = fetchCloudAssets
var connectDefaultCloudAssetFn = connectCloudAsset
var fetchDefaultCloudAssetsV2Fn = fetchCloudAssetsV2
var connectDefaultCloudAssetV2Fn = connectCloudAssetV2
var refreshDefaultCloudCertificateFn = refreshCertsForAuth

// Prepare the selected session before discovery or dialing. Shared by the
// auth picker, Cloud selectors and direct-device connection recovery.
// X.509 renewal remains first; sign-in re-issuance is current-context only.
func prepareDefaultCloudCertificate(ctx context.Context, auth *config.AuthConfig) error {
	if auth == nil || len(auth.Certificates) == 0 {
		return nil
	}
	// Renewal saves the whole config, even for non-OAuth sessions. Serialize
	// it with token rotation and reload before using or persisting credentials.
	unlock, err := acquireAuthRefreshLock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := reloadOAuthSession(auth); err != nil {
		return err
	}
	if err := requireAppTunnelOperator(ctx, auth); err != nil {
		return err
	}
	if len(auth.Certificates) == 0 {
		return nil
	}
	// A future held leaf is a clock problem, not issuance authority. Refuse
	// before either renewal path can spend. Malformed leaves are diagnosed
	// by the connection as before.
	if auth.OAuthIssuer != "" {
		if leaf, parseErr := certs.ParseStoredLeaf(auth.Certificates[0].PemCertificate); parseErr == nil {
			if err := clockskew.NotBefore("operator certificate", leaf.NotBefore, timeNowFn()); err != nil {
				return fmt.Errorf("%w; check this computer's clock", err)
			}
		}
	}
	previous := auth.Certificates[0].PemCertificate
	err = ensureFreshCertificateFn(ctx, auth)
	if len(auth.Certificates) == 0 {
		return err
	}
	// Preserve successful X.509 renewal, even if PKI deliberately returns a
	// short lifetime. Never immediately follow it with another issuance.
	if auth.Certificates[0].PemCertificate != previous {
		return err
	}
	notAfter, expiryErr := leafNotAfterFn(auth.Certificates[0].PemCertificate)
	if expiryErr != nil {
		return err
	}
	now := timeNowFn()
	if !certNeedsRenewal(notAfter, now, certificateRenewalMargin(auth.Certificates[0].PemCertificate)) {
		return err
	}
	if auth.OAuthIssuer != "" && auth.ServiceAccount == "" {
		err = reissueCurrentCertificate(ctx, auth)
		var persistence certificatePersistenceError
		if err == nil || isOIDCSignInRefused(err) || errors.As(err, &persistence) || ctx.Err() != nil {
			return err
		}
	}
	if timeNowFn().Before(notAfter) {
		if err != nil {
			if auth.OAuthIssuer == "" {
				reportStaleCertificate(err)
			} else {
				plainNotice("Certificate replacement failed; using the still-valid certificate: %v", err)
			}
		}
		return nil
	}
	if err == nil {
		err = errCertExpired
	}
	return err
}

func connectCloudDeviceSelector(ctx context.Context, selector cloudDeviceSelector) (*SelectedDevice, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	auth, err := selector.auth(cfg)
	if err != nil {
		return nil, err
	}
	if err := prepareDefaultCloudCertificate(ctx, auth); err != nil {
		return nil, fmt.Errorf("preparing Cloud device certificate: %w", err)
	}
	// Certificate preparation reloads and can renew the selected session.
	if err := requireAppTunnelOperator(ctx, auth); err != nil {
		return nil, err
	}
	if !selector.matches(auth) {
		return nil, selector.missingAuth()
	}
	if conn, err := desktopExistingCloudConnection(ctx, auth, selector.String()); conn != nil || err != nil {
		if err != nil {
			return nil, err
		}
		return &SelectedDevice{Agent: conn, Selector: selector.String()}, nil
	}
	ctx, cancelBrowse := startCloudLANBrowse(ctx)
	defer cancelBrowse()
	if selector.TenantUUID != "" {
		assets, err := fetchDefaultCloudAssetsV2Fn(ctx, auth, true)
		if err != nil {
			return nil, err
		}
		for _, asset := range assets {
			if asset.GetId() != selector.AssetUUID {
				continue
			}
			if err := requireAppTunnelDevice(ctx, auth, cloudDiscoveryDevice{v2: asset, key: asset.GetId()}); err != nil {
				return nil, err
			}
			if isLiteCloudAsset(asset) {
				return cloudLiteSelectedDevice(auth, asset, selector.String())
			}
			conn, err := connectDefaultCloudAssetV2Fn(ctx, auth, asset, os.Getenv("WENDY_BROKER_URL"))
			if err != nil {
				return nil, err
			}
			return &SelectedDevice{Agent: conn, Selector: selector.String()}, nil
		}
		if err := explainCloudSelectorMissV2(ctx, auth, selector, assets); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("cloud asset %s in tenant %s is offline or unavailable; choose another device with --device", selector.AssetUUID, config.OrganizationLabel(selector.Endpoint, selector.TenantUUID))
	}
	assets, err := fetchDefaultCloudAssetsFn(ctx, auth)
	if err != nil {
		return nil, err
	}
	for _, asset := range assets {
		if asset.GetId() != selector.AssetID {
			continue
		}
		if err := requireAppTunnelDevice(ctx, auth, cloudDiscoveryDevice{legacy: asset, key: fmt.Sprint(asset.GetId())}); err != nil {
			return nil, err
		}
		conn, err := connectDefaultCloudAssetFn(ctx, auth, asset, os.Getenv("WENDY_BROKER_URL"))
		if err != nil {
			return nil, err
		}
		return &SelectedDevice{Agent: conn, Selector: selector.String()}, nil
	}
	if err := explainCloudSelectorMissLegacy(ctx, auth, selector, assets); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("cloud asset %d in organization %s is offline or unavailable; choose another device with --device", selector.AssetID, orgLabel(selector.Endpoint, selector.OrgID))
}

// Keep a narrow seam for front-door routing tests without starting a real VM
// or opening a cloud tunnel.
var connectCloudDeviceSelectorFn = connectCloudDeviceSelector

var resolveLiteBLESelector = providers.ResolveLiteBLESelector

var connectOperatorMeshSelector = sessionbroker.ConnectOperator
var describeOperatorMeshTarget = sessionbroker.DescribeOperatorTarget

func connectNamedDeviceSelector(ctx context.Context, device string, suppressUpdate bool) (*SelectedDevice, bool, error) {
	if selected, matched, err := connectPrivateDeviceAlias(ctx, device, suppressUpdate); matched {
		return selected, true, err
	}
	if external, matched, err := resolveLiteBLESelector(ctx, device); matched {
		if err != nil {
			return nil, true, err
		}
		return &SelectedDevice{External: &external, Provider: providers.ProviderForKey("wendy-lite"), Selector: device, PinKey: device}, true, nil
	}
	if strings.HasPrefix(device, "mesh:") && !strings.HasPrefix(device, "mesh://") {
		picked, err := connectMeshSelector(ctx, device)
		return picked, true, err
	}
	if _, matched, err := sessionbroker.ParseMeshSelector(device); matched {
		if err != nil {
			return nil, true, err
		}
		info, err := describeOperatorMeshTarget(ctx, device)
		if err != nil {
			return nil, true, err
		}
		if info.Platform == "Lite" {
			external, err := providers.MeshLiteDevice(info)
			if err != nil {
				return nil, true, err
			}
			provider := providers.ProviderForKey("wendy-lite")
			return &SelectedDevice{External: &external, Provider: provider, Selector: device, PinKey: device}, true, nil
		}
		client, err := connectDesktopMeshAgent(ctx, device)
		if err != nil {
			return nil, true, err
		}
		return &SelectedDevice{Agent: client, Selector: device, PinKey: device}, true, nil
	}
	if selector, matched, err := parseCloudDeviceSelector(device); matched {
		if err != nil {
			return nil, true, err
		}
		picked, err := connectCloudDeviceSelectorFn(ctx, selector)
		return picked, true, err
	}
	if name, matched, err := simulatorName(device); matched || err != nil {
		if err != nil {
			return nil, true, err
		}
		picked, err := connectSimulatorChoiceFn(ctx, &simulatorChoice{Name: name}, suppressUpdate)
		return picked, true, err
	}
	return connectMeshName(ctx, device, suppressUpdate)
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
			target, handled, err := connectUnboundSetupTarget(withWiFiSetupSelection(ctx), pinKeyForAddr(addr), addr)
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
