package commands

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func TestLiteEnrollmentPickerChoosesUSB(t *testing.T) {
	isolateEnrollmentTrustIntegration(t)
	auth := fakeAuth(t)
	setTempConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})
	oldAuth, oldFresh := pickAuthSessionFn, ensureFreshCertificateFn
	oldPick, oldConnect := pickTargetDeviceFn, connectLiteEnrollmentFn
	t.Cleanup(func() {
		pickAuthSessionFn, ensureFreshCertificateFn = oldAuth, oldFresh
		pickTargetDeviceFn, connectLiteEnrollmentFn = oldPick, oldConnect
	})
	pickAuthSessionFn = func(*config.Config) (*config.AuthConfig, error) { return auth, nil }
	ensureFreshCertificateFn = func(context.Context, *config.AuthConfig) error { return nil }

	const port = "/dev/cu.usbmodem2101"
	usb := models.ExternalDevice{ID: "wendy-lite:" + port, DisplayName: "desk", ProviderKey: "wendy-lite",
		ConnectionInfo: map[string]string{"type": "USB", "serialPort": port, "deviceId": "a1b2c3d4e5f6"}}
	// A stale LAN advertisement can still carry the previous enrollment UUID
	// after the board has gone back to reporting its hardware ID over USB.
	lan := models.ExternalDevice{ID: "wendy-lite:desk.local", DisplayName: "desk", ProviderKey: "wendy-lite",
		ConnectionInfo: map[string]string{"type": "LAN", "ip": "192.0.2.10", "deviceId": liteUnenrollDeviceID}}
	provider := &providers.MicroWendyProvider{}
	pickTargetDeviceFn = func(ctx context.Context, _ map[string]bool, _, suppressUpdate, disableEnroll bool) (*SelectedDevice, error) {
		local := tui.NewPicker()
		local.MergeItem = mergePickerItem
		m := newDevicePickerModel(ctx, local, auth, 0, disableEnroll, devicePickerLocalTab)
		m, _ = m.updateLocal(tea.WindowSizeMsg{Width: 100, Height: 20})
		m, _ = m.updateLocal(tui.PickerAddMsg{Items: []tui.PickerItem{externalProviderPickerItem(provider, &lan)}})
		if view := m.View(); strings.Contains(view, "desk") || !strings.Contains(view, "USB") {
			t.Fatalf("LAN arrived first, expected USB guidance without a selectable LAN row:\n%s", view)
		}
		m, _ = m.updateLocal(tui.PickerAddMsg{Items: []tui.PickerItem{
			externalProviderPickerItem(provider, &usb), externalProviderPickerItem(provider, &lan),
		}})
		if view := m.View(); strings.Count(view, "desk") != 1 || !strings.Contains(view, port) || strings.Contains(view, "192.0.2.10") {
			t.Fatalf("expected one USB row:\n%s", view)
		}
		m, _ = m.updateLocal(tea.KeyMsg{Type: tea.KeyEnter})
		return connectLocalPickerChoice(ctx, m.selectedLocal(), suppressUpdate)
	}
	stop := errors.New("stop at USB connection")
	connectLiteEnrollmentFn = func(_ context.Context, got models.ExternalDevice) (liteEnrollmentDevice, error) {
		if !reflect.DeepEqual(got, usb) {
			t.Fatalf("connected to %+v, want selected USB board %+v", got, usb)
		}
		return nil, stop
	}
	for _, cmd := range []*cobra.Command{newDeviceEnrollCmd(), newCloudEnrollDeviceCmd()} {
		cmd.SetContext(t.Context())
		if err := cmd.RunE(cmd, nil); !errors.Is(err, stop) {
			t.Fatalf("%s: expected USB connection, got %v", cmd.Name(), err)
		}
	}
}

func TestLiteEnrollmentPickerDistinguishesUSBPorts(t *testing.T) {
	ctx := withDevicePickerPurpose(t.Context(), enrollmentPicker)
	local := tui.NewPicker()
	local.MergeItem = mergePickerItem
	m := newDevicePickerModel(ctx, local, nil, 0, true, devicePickerLocalTab)
	m, _ = m.updateLocal(tea.WindowSizeMsg{Width: 100, Height: 20})
	for _, port := range []string{"/dev/ttyACM0", "/dev/ttyACM1"} {
		board := &models.ExternalDevice{ID: "wendy-lite:" + port, DisplayName: "desk", ProviderKey: "wendy-lite",
			ConnectionInfo: map[string]string{"type": "USB", "serialPort": port, "deviceId": "id-" + port}}
		m, _ = m.updateLocal(tui.PickerAddMsg{Items: []tui.PickerItem{externalProviderPickerItem(&providers.MicroWendyProvider{}, board)}})
	}
	if view := m.View(); !strings.Contains(view, "/dev/ttyACM0") || !strings.Contains(view, "/dev/ttyACM1") {
		t.Fatalf("same-name USB boards need distinguishable rows:\n%s", view)
	}
	m, _ = m.updateLocal(tea.KeyMsg{Type: tea.KeyDown})
	m, _ = m.updateLocal(tea.KeyMsg{Type: tea.KeyEnter})
	got, err := connectLocalPickerChoice(ctx, m.selectedLocal(), false)
	if err != nil || got.External == nil || got.External.ConnectionInfo["serialPort"] != "/dev/ttyACM1" {
		t.Fatalf("selected the wrong USB port: %+v, %v", got, err)
	}
}

func TestLiteSimulatorIsNotAnEmptyStoreDuringEnrollment(t *testing.T) {
	m := newSimulatorPickerModel(withDevicePickerPurpose(t.Context(), enrollmentPicker))
	m, _ = m.Update(simulatorVMsMsg{vms: []vm.Status{
		{Name: defaultSimulatorVMName, Meta: vm.Meta{Profile: vm.ProfileWendyLiteNative}},
	}})
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.selected() != nil || m.createRequested() {
		t.Fatal("filtering Lite simulators offered to select or create an existing VM")
	}
}

func TestLiteNetworkRowsHiddenOnlyDuringEnrollment(t *testing.T) {
	ble := models.ExternalDevice{ID: "wendy-lite:ble", DisplayName: "lite-ble", ProviderKey: "wendy-lite",
		ConnectionInfo: map[string]string{"type": "BLE", "deviceId": "ble"}}
	nearby := tui.PickerAddMsg{Items: []tui.PickerItem{
		externalProviderPickerItem(&providers.MicroWendyProvider{}, &ble),
		meshPickerItem(&models.MeshDevice{Name: "lite-mesh", Platform: "Lite"}),
		lanPickerItem(models.LANDevice{DisplayName: "lite-lan", WendyLite: true}, true, tui.ProbeOK),
		lanPickerItem(models.LANDevice{DisplayName: "agent-lan", Hostname: "agent.local"}, true, tui.ProbeOK),
	}}
	lite, agent := liteCloudAsset(), &cloudpbv2.Asset{Name: "agent-cloud", Id: "agent"}
	cloud := cloudScanMsg{devices: []cloudDiscoveryDevice{
		{cloudAssetMetadata: lite, v2: lite, key: lite.GetId()},
		{cloudAssetMetadata: agent, v2: agent, key: agent.GetId()},
	}}
	sim := simulatorVMsMsg{vms: []vm.Status{
		{Name: "lite-sim", Meta: vm.Meta{Profile: vm.ProfileWendyLite}},
		stoppedVM("agent-sim", ""),
	}}
	for _, purpose := range []devicePickerPurpose{enrollmentPicker, unspecifiedDevicePicker} {
		ctx := withDevicePickerPurpose(t.Context(), purpose)
		m := newDevicePickerModel(ctx, tui.NewPicker(), pickerAuth(7), 0, true, devicePickerLocalTab)
		m, _ = m.updateLocal(nearby)
		m, _ = m.updateSimulator(sim)
		m, _ = m.updateCloud(cloud)
		for _, tab := range deviceTabOrder() {
			m.active = tab
			view := m.View()
			if !strings.Contains(view, "agent-") {
				t.Fatalf("missing WendyOS device on tab %d:\n%s", tab, view)
			}
			for _, name := range map[devicePickerTab][]string{
				devicePickerLocalTab:     {"lite-ble", "lite-lan", "lite-mesh"},
				devicePickerCloudTab:     {lite.GetName()},
				devicePickerSimulatorTab: {"lite-sim"},
			}[tab] {
				if strings.Contains(view, name) != (purpose != enrollmentPicker) {
					t.Fatalf("wrong visibility for %q with picker purpose %d:\n%s", name, purpose, view)
				}
			}
		}
	}
}

func restorePickerEnrollmentFunctions(t *testing.T) {
	t.Helper()
	connect, wifi, enroll := connectPickerEnrollmentFn, promptPickerEnrollmentWifiFn, runPickerEnrollmentFn
	t.Cleanup(func() {
		connectPickerEnrollmentFn, promptPickerEnrollmentWifiFn, runPickerEnrollmentFn = connect, wifi, enroll
	})
}

func TestEnrollLocalPickerDeviceUsesHighlightedDevice(t *testing.T) {
	for _, enrollmentErr := range []error{nil, errors.New("enrollment failed")} {
		name := "success"
		if enrollmentErr != nil {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) {
			restorePickerEnrollmentFunctions(t)
			oldDevice, oldJSON := deviceFlag, jsonOutput
			deviceFlag, jsonOutput = "another-device.local", false
			t.Cleanup(func() { deviceFlag, jsonOutput = oldDevice, oldJSON })

			type selectionKey struct{}
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), selectionKey{}, "selected-device"))
			defer cancel()
			item := &tui.PickerItem{Name: "Highlighted device", Address: "192.0.2.10"}
			auth := &config.AuthConfig{
				CloudGRPC:    "selected-cloud.example:443",
				Certificates: []config.CertificateInfo{{OrganizationID: 27}},
			}
			closed := false
			conn := &grpcclient.AgentConnection{
				Host:         item.Address,
				ExtraClosers: []io.Closer{closeTracker{closed: &closed}},
			}
			var calls []string
			connectPickerEnrollmentFn = func(gotCtx context.Context, gotItem *tui.PickerItem, suppressUpdateCheck bool) (*SelectedDevice, error) {
				if gotCtx != ctx || gotItem != item || !suppressUpdateCheck {
					t.Fatalf("connect received context=%v item=%p suppressUpdateCheck=%v", gotCtx == ctx, gotItem, suppressUpdateCheck)
				}
				calls = append(calls, "connect")
				return &SelectedDevice{Agent: conn}, nil
			}
			promptPickerEnrollmentWifiFn = func(gotCtx context.Context, gotConn *grpcclient.AgentConnection) error {
				target, _ := gotCtx.Value(wifiCredentialTargetKey{}).(*SelectedDevice)
				if gotCtx.Value(selectionKey{}) != "selected-device" || gotCtx.Err() != ctx.Err() || target == nil || target.Agent != conn || gotConn != conn || closed {
					t.Fatal("WiFi prompt did not receive the live highlighted connection and its selected target")
				}
				calls = append(calls, "wifi")
				return nil
			}
			runPickerEnrollmentFn = func(gotCtx context.Context, gotConn *grpcclient.AgentConnection, gotAuth *config.AuthConfig, name string, orgOverride int32, _ ...string) error {
				if gotCtx.Value(selectionKey{}) != "selected-device" || gotCtx.Err() != ctx.Err() || gotCtx.Value(enrollmentBindingRecorderKey{}) == nil || gotConn != conn || gotAuth != auth || name != "" || orgOverride != 0 || closed {
					t.Fatal("enrollment did not receive the live highlighted connection and selected cloud session with normal name/org prompts")
				}
				calls = append(calls, "enroll")
				return enrollmentErr
			}

			stderr := captureStderr(t, func() {
				if err := enrollLocalPickerDevice(ctx, item, auth, true); !errors.Is(err, enrollmentErr) {
					t.Fatalf("enrollLocalPickerDevice() error = %v, want %v", err, enrollmentErr)
				}
			})
			if stderr != "" {
				t.Errorf("enrollment printed an unnecessary provisioning hint: %q", stderr)
			}
			if !reflect.DeepEqual(calls, []string{"connect", "wifi", "enroll"}) {
				t.Errorf("workflow calls = %v", calls)
			}
			if !closed {
				t.Error("enrollment left the device connection open")
			}
			if deviceFlag != "another-device.local" {
				t.Errorf("enrollment changed --device to %q", deviceFlag)
			}
		})
	}
}

func TestEnrollLocalPickerDeviceRequiresCloudAuthBeforeConnecting(t *testing.T) {
	restorePickerEnrollmentFunctions(t)
	connectPickerEnrollmentFn = func(context.Context, *tui.PickerItem, bool) (*SelectedDevice, error) {
		t.Fatal("connected without a usable cloud account")
		return nil, nil
	}
	for _, auth := range []*config.AuthConfig{nil, {CloudGRPC: "cloud.example:443"}} {
		if err := enrollLocalPickerDevice(context.Background(), nil, auth, false); err == nil {
			t.Error("expected an authentication error")
		}
	}
}

func TestEnrollLocalPickerDeviceRejectsBluetoothFallback(t *testing.T) {
	restorePickerEnrollmentFunctions(t)
	connectPickerEnrollmentFn = func(context.Context, *tui.PickerItem, bool) (*SelectedDevice, error) {
		return &SelectedDevice{Bluetooth: &models.BluetoothDevice{DisplayName: "Highlighted device"}}, nil
	}
	promptPickerEnrollmentWifiFn = func(context.Context, *grpcclient.AgentConnection) error {
		t.Fatal("prompted for WiFi on an unsupported enrollment transport")
		return nil
	}
	runPickerEnrollmentFn = func(context.Context, *grpcclient.AgentConnection, *config.AuthConfig, string, int32, ...string) error {
		t.Fatal("attempted enrollment on an unsupported transport")
		return nil
	}
	auth := &config.AuthConfig{Certificates: []config.CertificateInfo{{OrganizationID: 27}}}
	err := enrollLocalPickerDevice(context.Background(), &tui.PickerItem{Name: "Highlighted device"}, auth, false)
	if err == nil || !strings.Contains(err.Error(), "requires a LAN connection") {
		t.Fatalf("enrollLocalPickerDevice() error = %v, want a LAN requirement", err)
	}
}

func TestEnrollLocalPickerDeviceStopsAfterWifiCancellation(t *testing.T) {
	restorePickerEnrollmentFunctions(t)
	closed := false
	conn := &grpcclient.AgentConnection{Host: "device.local", ExtraClosers: []io.Closer{closeTracker{closed: &closed}}}
	connectPickerEnrollmentFn = func(context.Context, *tui.PickerItem, bool) (*SelectedDevice, error) {
		return &SelectedDevice{Agent: conn}, nil
	}
	promptPickerEnrollmentWifiFn = func(context.Context, *grpcclient.AgentConnection) error {
		return ErrUserCancelled
	}
	runPickerEnrollmentFn = func(context.Context, *grpcclient.AgentConnection, *config.AuthConfig, string, int32, ...string) error {
		t.Fatal("enrollment continued after WiFi cancellation")
		return nil
	}
	auth := &config.AuthConfig{Certificates: []config.CertificateInfo{{OrganizationID: 27}}}
	err := enrollLocalPickerDevice(context.Background(), &tui.PickerItem{}, auth, true)
	if !errors.Is(err, ErrUserCancelled) {
		t.Fatalf("got %v, want cancellation", err)
	}
	if !closed {
		t.Fatal("connection was not closed")
	}
}
