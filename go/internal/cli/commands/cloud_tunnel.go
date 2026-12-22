package commands

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudroster"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

const maxCloudAssets = cloudsession.MaxAssets

// Cloud connection setup includes authorization, broker admission, end-to-end
// device TLS, and HTTP/2 startup. A borrowed BLE uplink can legitimately take
// longer than gRPC's default 20-second connection budget across these steps.
const cloudAgentConnectTimeout = cloudrelay.ConnectionSetupTimeout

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
	return cloudsession.Context(ctx, auth, cloudaccess.EnsureCloudAccessToken)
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
	return agentdial.RefuseIdentity("Cloud device %q has identity %s, which does not match the identity saved for it (%s). Choose the device explicitly, or clear the saved identity with 'wendy device unpin' if it was re-enrolled.", deviceName, actual.IdentityKey(), expected.IdentityKey())
}

func cloudDiscoveryIdentity(auth *config.AuthConfig, asset cloudDiscoveryDevice) certs.WendyIdentity {
	return cloudroster.Identity(auth, asset.key, asset.v2)
}

func connectCloudAsset(ctx context.Context, auth *config.AuthConfig, asset *cloudpb.Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	return connectCloudDiscoveryDevice(ctx, auth, cloudDiscoveryDevice{cloudAssetMetadata: asset, legacy: asset, key: fmt.Sprint(asset.GetId())}, brokerURL)
}

func connectCloudAssetV2(ctx context.Context, auth *config.AuthConfig, asset *cloudpbv2.Asset, brokerURL string) (*grpcclient.AgentConnection, error) {
	return connectCloudDiscoveryDevice(ctx, auth, cloudDiscoveryDevice{cloudAssetMetadata: asset, v2: asset, key: asset.GetId()}, brokerURL)
}

func (d cloudDiscoveryDevice) transportAsset() cloudtransport.Asset {
	return cloudtransport.Asset{Legacy: d.legacy, V2: d.v2}
}

func connectCloudDiscoveryDevice(ctx context.Context, auth *config.AuthConfig, asset cloudDiscoveryDevice, brokerURL string) (*grpcclient.AgentConnection, error) {
	return cliCloudTransport().Connect(ctx, auth, asset.transportAsset(), brokerURL)
}

// cloudAgentRestartTimeout is how long waitForCloudDeviceRestart waits for an
// agent reached through Cloud to answer again after it restarts. It is longer
// than a LAN restart wait: the new agent process must first register its
// presence with the Cloud relay again, and only then can a new tunnel reach it.
const cloudAgentRestartTimeout = agentroute.RestartBudget

var waitForCloudDeviceRestart = cloudtransport.WaitForRestart

func openBrokerTunnel(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, assetID int32, remotePort uint32) (net.Conn, error) {
	return cloudtransport.OpenBrokerTunnel(ctx, brokerConn, auth, assetID, remotePort)
}

func (d cloudDiscoveryDevice) openTunnel(ctx context.Context, brokerConn *grpc.ClientConn, auth *config.AuthConfig, remotePort uint32, flow cloudTCPFlow) (net.Conn, error) {
	return cliCloudTransport().OpenTunnel(ctx, d.transportAsset(), brokerConn, auth, remotePort, flow)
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
	return cloudsession.Dial(auth, cloudaccess.EnsureCloudAccessToken)
}
