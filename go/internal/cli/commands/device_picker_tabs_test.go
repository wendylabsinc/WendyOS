package commands

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"

	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

func TestDevicePickerFramesFitTerminal(t *testing.T) {
	for _, purpose := range []devicePickerPurpose{unspecifiedDevicePicker, mainDevicePicker} {
		m := newDevicePickerModel(withDevicePickerPurpose(context.Background(), purpose), tui.NewPicker(), pickerAuth(7), 0, true, devicePickerLocalTab)
		var items []tui.PickerItem
		var assets []*cloudpb.Asset
		for i := range 60 {
			name := fmt.Sprintf("device-%02d", i)
			items = append(items, tui.PickerItem{Name: name, Insecure: true, Probe: tui.ProbeFailed})
			assets = append(assets, &cloudpb.Asset{Id: int32(i + 1), Name: name})
		}
		next, _ := m.Update(devicePickerLocalMsg{tui.PickerAddMsg{Items: items}})
		m = next.(devicePickerModel)
		next, _ = m.Update(devicePickerCloudMsg{cloudScanMsg{assets: assets}})
		m = next.(devicePickerModel)
		m.cloudOrg = strings.Repeat("Long organization name ", 10)
		for _, size := range []tea.WindowSizeMsg{{Width: 100, Height: 24}, {Width: 40, Height: 16}, {Width: 80, Height: 40}, {Width: 20, Height: 5}} {
			next, _ = m.Update(size)
			m = next.(devicePickerModel)
			for _, tab := range deviceTabOrder() {
				m.active = tab
				view := m.View()
				if lipgloss.Height(view) > size.Height || lipgloss.Width(view) > size.Width {
					t.Fatalf("purpose=%d tab=%d size=%+v: frame is %dx%d\n%s", purpose, tab, size, lipgloss.Width(view), lipgloss.Height(view), view)
				}
				if strings.HasSuffix(view, "\n") {
					t.Fatal("trailing newline can scroll the terminal")
				}
			}
		}
	}
}

func TestDevicePickerLastRowVisibleAndInterruptClearsFrame(t *testing.T) {
	for _, tab := range []devicePickerTab{devicePickerLocalTab, devicePickerCloudTab} {
		m := newDevicePickerModel(context.Background(), tui.NewPicker(), pickerAuth(7), 0, true, tab)
		var items []tui.PickerItem
		var assets []*cloudpb.Asset
		for i := range 60 {
			name := fmt.Sprintf("device-%02d", i)
			items = append(items, tui.PickerItem{Name: name})
			assets = append(assets, &cloudpb.Asset{Id: int32(i + 1), Name: name})
		}
		for _, msg := range []tea.Msg{devicePickerLocalMsg{tui.PickerAddMsg{Items: items}}, devicePickerCloudMsg{cloudScanMsg{assets: assets}}, tea.WindowSizeMsg{Width: 100, Height: 24}} {
			next, _ := m.Update(msg)
			m = next.(devicePickerModel)
		}
		for range 60 {
			next, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
			m = next.(devicePickerModel)
		}
		if !strings.Contains(m.View(), "device-59") {
			t.Fatalf("tab=%d: selected last row is hidden: %s", tab, m.View())
		}
		next, cmd := m.Update(tui.InterruptFilter(m, tea.InterruptMsg{}))
		if cmd == nil || next.View() != "" {
			t.Fatalf("tab=%d: interrupt left a frame: %q", tab, next.View())
		}
	}
}

func TestDevicePickerShortTerminalKeepsTheSelectionUnderTheBanner(t *testing.T) {
	for _, size := range []tea.WindowSizeMsg{{Width: 100, Height: 9}, {Width: 60, Height: 10}, {Width: 30, Height: 12}, {Width: 100, Height: 14}, {Width: 100, Height: 24}} {
		for _, tab := range []devicePickerTab{devicePickerLocalTab, devicePickerCloudTab} {
			m := newDevicePickerModel(withDevicePickerPurpose(context.Background(), mainDevicePicker), tui.NewPicker(), pickerAuth(7), 0, true, tab)
			var items []tui.PickerItem
			var assets []*cloudpb.Asset
			for i := range 30 {
				name := fmt.Sprintf("device-%02d", i)
				items = append(items, tui.PickerItem{Name: name})
				assets = append(assets, &cloudpb.Asset{Id: int32(i + 1), Name: name})
			}
			for _, msg := range []tea.Msg{devicePickerLocalMsg{tui.PickerAddMsg{Items: items}}, devicePickerCloudMsg{cloudScanMsg{assets: assets}}, size} {
				next, _ := m.Update(msg)
				m = next.(devicePickerModel)
			}
			for i := range 30 {
				view := ansi.Strip(m.View())
				if !strings.Contains(view, fmt.Sprintf("device-%02d", i)) || lipgloss.Height(view) > size.Height {
					t.Fatalf("tab=%d size=%dx%d cursor=%d: selected row hidden or frame too tall:\n%s", tab, size.Width, size.Height, i, view)
				}
				// At 9 rows the cloud tab's organization line leaves no room, and
				// the clip drops the banner before the selected row.
				if size.Height >= 10 && !strings.Contains(view, "MAIN DEVICE") {
					t.Fatalf("tab=%d size=%dx%d: banner title lost:\n%s", tab, size.Width, size.Height, view)
				}
				next, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
				m = next.(devicePickerModel)
			}
		}
	}
}

func pickerAuth(orgID int) *config.AuthConfig {
	return &config.AuthConfig{
		CloudGRPC:    "cloud.example:443",
		Certificates: []config.CertificateInfo{{OrganizationID: orgID}},
	}
}

func TestDevicePickerShowsLocalAndCloudTabs(t *testing.T) {
	m := newDevicePickerModel(context.Background(), tui.NewPicker(), nil, 0, false, devicePickerLocalTab)
	updated, _ := m.Update(devicePickerLocalMsg{msg: tui.PickerAddMsg{Items: []tui.PickerItem{{Name: "local-pi"}}}})
	m = updated.(devicePickerModel)

	view := m.View()
	for _, want := range []string{"Nearby", "Cloud", "tab switch", "local-pi"} {
		if !strings.Contains(view, want) {
			t.Fatalf("local picker view does not contain %q: %q", want, view)
		}
	}
}

// tabTo presses Tab until the model lands on want, so a test that cares about
// one tab does not encode how many tabs precede it. Returns the cmd from the
// last press, which is what the lazy-start assertions read.
func tabTo(t *testing.T, m devicePickerModel, want devicePickerTab) (devicePickerModel, tea.Cmd) {
	t.Helper()
	var cmd tea.Cmd
	for range len(deviceTabOrder()) {
		if m.active == want {
			return m, cmd
		}
		var updated tea.Model
		updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyTab})
		m = updated.(devicePickerModel)
	}
	if m.active != want {
		t.Fatalf("never reached tab %v", want)
	}
	return m, cmd
}

func TestDevicePickerLoggedOutCloudTabOffersLoginRow(t *testing.T) {
	m := newDevicePickerModel(context.Background(), tui.NewPicker(), nil, 0, false, devicePickerLocalTab)
	m, _ = tabTo(t, m, devicePickerCloudTab)

	view := m.View()
	for _, want := range []string{"Wendy Cloud login", "Not logged in", "enter log in"} {
		if !strings.Contains(view, want) {
			t.Fatalf("logged-out cloud view does not contain %q: %q", want, view)
		}
	}

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(devicePickerModel)
	if cmd == nil {
		t.Fatal("login row did not quit the picker")
	}
	if m.action != devicePickerLogin {
		t.Fatalf("action = %v, want login", m.action)
	}
}

func TestDevicePickerStartsCloudDiscoveryOnFirstCloudTabVisit(t *testing.T) {
	m := newDevicePickerModel(context.Background(), tui.NewPicker(), pickerAuth(7), 7, false, devicePickerLocalTab)
	if m.cloudStarted {
		t.Fatal("cloud discovery started before the Cloud tab was visited")
	}

	m, cmd := tabTo(t, m, devicePickerCloudTab)
	if !m.cloudStarted {
		t.Fatal("cloud discovery did not start on the first Cloud tab visit")
	}
	if cmd == nil {
		t.Fatal("first Cloud tab visit did not schedule discovery")
	}

	m, cmd = tabTo(t, m, devicePickerLocalTab)
	if cmd != nil {
		t.Fatal("returning to Local unexpectedly restarted cloud discovery")
	}
	_, cmd = tabTo(t, m, devicePickerCloudTab)
	if cmd != nil {
		t.Fatal("second Cloud tab visit restarted cloud discovery")
	}
}

func TestDevicePickerCloudTabShowsDefaultOrgAndSwitchHotkey(t *testing.T) {
	auth := pickerAuth(7)
	m := newDevicePickerModel(context.Background(), tui.NewPicker(), auth, 7, false, devicePickerLocalTab)
	m.active = devicePickerCloudTab
	updated, _ := m.Update(devicePickerOrgMsg{name: "Robotics"})
	m = updated.(devicePickerModel)

	view := m.View()
	for _, want := range []string{"Organization: Robotics", "default", "o switch"} {
		if !strings.Contains(view, want) {
			t.Fatalf("authenticated cloud view does not contain %q: %q", want, view)
		}
	}

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'o'}})
	m = updated.(devicePickerModel)
	if cmd == nil {
		t.Fatal("org switch hotkey did not quit the picker")
	}
	if m.action != devicePickerSwitchOrg {
		t.Fatalf("action = %v, want switch org", m.action)
	}
}

func TestDevicePickerSelectsCloudAsset(t *testing.T) {
	auth := pickerAuth(7)
	m := newDevicePickerModel(context.Background(), tui.NewPicker(), auth, 7, false, devicePickerLocalTab)
	m.active = devicePickerCloudTab
	asset := &cloudpb.Asset{Id: 42, Name: "cloud-pi"}

	updated, _ := m.Update(devicePickerCloudMsg{msg: cloudScanMsg{assets: []*cloudpb.Asset{asset}}})
	m = updated.(devicePickerModel)
	if !strings.Contains(m.View(), "cloud-pi") {
		t.Fatalf("cloud asset missing from view: %q", m.View())
	}

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(devicePickerModel)
	if cmd == nil {
		t.Fatal("selecting a cloud asset did not quit the picker")
	}
	if got := m.selectedCloud(); got == nil || got.GetId() != 42 {
		t.Fatalf("selected cloud asset = %v, want id 42", got)
	}
}

func TestTagDevicePickerCmdPreservesBatchChildren(t *testing.T) {
	cmd := tagDevicePickerCmd(tea.Batch(
		func() tea.Msg { return "first" },
		func() tea.Msg { return "second" },
	), devicePickerCloudTab)
	batch, ok := cmd().(tea.BatchMsg)
	if !ok {
		t.Fatal("tagged batch returned unexpected message type")
	}
	if len(batch) != 2 {
		t.Fatalf("tagged batch children = %d, want 2", len(batch))
	}
	for i, child := range batch {
		msg, ok := child().(devicePickerCloudMsg)
		if !ok {
			t.Fatalf("child %d returned unexpected message type", i)
		}
		if msg.msg == nil {
			t.Fatalf("child %d lost its payload", i)
		}
	}
}

func TestDevicePickerInitialAuthUsesDefaultOrg(t *testing.T) {
	cfg := &config.Config{
		DefaultOrgID: 9,
		Auth: []config.AuthConfig{
			*pickerAuth(7),
			*pickerAuth(9),
		},
	}
	if got := devicePickerInitialAuth(cfg); cloudAuthOrgID(got) != 9 {
		t.Fatalf("initial org = %d, want default org 9", cloudAuthOrgID(got))
	}
}

func TestDevicePickerEnrollsHighlightedLocalDevice(t *testing.T) {
	ctx := context.Background()
	first := lanPickerItem(models.LANDevice{DisplayName: "alpha", Hostname: "alpha.local", Port: agentdial.DefaultPort}, true, tui.ProbeOK)
	second := lanPickerItem(models.LANDevice{DisplayName: "beta", Hostname: "beta.local", Port: agentdial.DefaultPort}, true, tui.ProbeOK)
	m := newDevicePickerModel(ctx, tui.NewPicker(), pickerAuth(7), 7, false, devicePickerLocalTab)
	updated, _ := m.Update(devicePickerLocalMsg{msg: tui.PickerAddMsg{Items: []tui.PickerItem{first, second}}})
	m = updated.(devicePickerModel)
	if !strings.Contains(m.View(), "e enroll") {
		t.Fatalf("authenticated local picker is missing enrollment hint: %q", m.View())
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = updated.(devicePickerModel)
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}})
	m = updated.(devicePickerModel)
	if cmd == nil || m.action != devicePickerEnroll {
		t.Fatalf("enroll result: cmd=%v action=%v", cmd != nil, m.action)
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("enrollment must quit the picker before prompting")
	}
	if m.enroll == nil || m.enroll.item == nil || m.enroll.item.Value != second.Value {
		t.Fatalf("enrollment did not capture the highlighted row: %+v", m.enroll)
	}
	if _, ok := m.choice(); ok || m.local.Selected() != nil || m.cancelled {
		t.Fatal("enrollment must not select a device for the command that opened the picker")
	}
	if m.View() != "" {
		t.Fatal("picker must clear its view for enrollment prompts")
	}
}

// The enroll command opens the picker only to select a device; it enrolls that
// device itself afterward. If the picker also offered 'e enroll', pressing it
// would enroll once here and again in the command — the double enrollment
// Copilot flagged. disableEnroll must suppress both the hint and the shortcut.
func TestDevicePickerEnrollSuppressed(t *testing.T) {
	ctx := context.Background()
	lan := lanPickerItem(models.LANDevice{DisplayName: "alpha", Hostname: "alpha.local", Port: agentdial.DefaultPort}, true, tui.ProbeOK)
	m := newDevicePickerModel(ctx, tui.NewPicker(), pickerAuth(7), 7, true, devicePickerLocalTab)
	updated, _ := m.Update(devicePickerLocalMsg{msg: tui.PickerAddMsg{Items: []tui.PickerItem{lan}}})
	m = updated.(devicePickerModel)
	if strings.Contains(m.View(), "e enroll") {
		t.Fatalf("suppressed picker still shows enrollment hint: %q", m.View())
	}
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}})
	m = updated.(devicePickerModel)
	if cmd != nil || m.action != devicePickerNoAction || (m.enroll != nil && m.enroll.item != nil) {
		t.Fatalf("suppressed 'e' requested enrollment: cmd=%v action=%v enroll=%+v", cmd != nil, m.action, m.enroll)
	}
}

func TestDevicePickerEnrollmentUnavailable(t *testing.T) {
	lan := lanPickerItem(models.LANDevice{DisplayName: "pi", Hostname: "pi.local", Port: agentdial.DefaultPort}, true, tui.ProbeOK)
	for _, tt := range []struct {
		name        string
		auth        *config.AuthConfig
		tab         devicePickerTab
		items       []tui.PickerItem
		wantHint    bool
		wantMessage string
	}{
		{name: "logged out", items: []tui.PickerItem{lan}},
		{name: "empty list", auth: pickerAuth(7), wantHint: true},
		{name: "cloud tab", auth: pickerAuth(7), tab: devicePickerCloudTab, items: []tui.PickerItem{lan}},
		{name: "simulator tab", auth: pickerAuth(7), tab: devicePickerSimulatorTab, items: []tui.PickerItem{lan}},
		{name: "Bluetooth only", auth: pickerAuth(7), wantHint: true, wantMessage: "Enrollment requires", items: []tui.PickerItem{{
			Name: "ble", Value: &pickerEntry{mergedDevice: &models.DiscoveredDevice{Bluetooth: &models.BluetoothDevice{DisplayName: "ble"}}},
		}}},
		{name: "external provider", auth: pickerAuth(7), wantHint: true, wantMessage: "Enrollment requires", items: []tui.PickerItem{{
			Name: "external", Value: &pickerEntry{externalDevice: &models.ExternalDevice{DisplayName: "external"}},
		}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newDevicePickerModel(context.Background(), tui.NewPicker(), tt.auth, 0, false, devicePickerLocalTab)
			updated, _ := m.Update(devicePickerLocalMsg{msg: tui.PickerAddMsg{Items: tt.items}})
			m = updated.(devicePickerModel)
			m.active = tt.tab
			if got := strings.Contains(m.View(), "e enroll"); got != tt.wantHint {
				t.Fatalf("enrollment hint = %v, want %v", got, tt.wantHint)
			}
			updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}})
			m = updated.(devicePickerModel)
			if m.action != devicePickerNoAction || (m.enroll != nil && m.enroll.item != nil) {
				t.Fatal("unavailable enrollment requested an action")
			}
			if _, ok := m.choice(); ok || m.cancelled {
				t.Fatal("unavailable enrollment must keep the picker open")
			}
			if tt.wantMessage != "" && !strings.Contains(m.View(), tt.wantMessage) {
				t.Fatalf("missing explanation %q: %q", tt.wantMessage, m.View())
			}
		})
	}
}

func TestDevicePickerFitsWindowAsRowsArrive(t *testing.T) {
	for _, width := range []int{60, 129} {
		for _, height := range []int{16, 24, 74} {
			t.Run(fmt.Sprintf("%dx%d", width, height), func(t *testing.T) {
				picker := tui.NewPicker()
				picker.MergeItem = mergePickerItem
				m := newDevicePickerModel(context.Background(), picker, nil, 0, false, devicePickerLocalTab)
				updated, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: height})
				m = updated.(devicePickerModel)
				for i := range 40 {
					dev := models.LANDevice{DisplayName: fmt.Sprintf("board-%02d", i), Hostname: fmt.Sprintf("board-%02d.local", i), IPAddress: "192.168.100.126", AgentVersion: "2026.10.18-meshtopology-e56e1ef-dev", OSVersion: "WendyOS-0.20.1", ProbeFailure: missingLANCredentials()}
					updated, _ = m.Update(devicePickerLocalMsg{msg: tui.PickerAddMsg{Items: []tui.PickerItem{lanPickerItem(dev, false, tui.ProbeFailed)}}})
					m = updated.(devicePickerModel)
					view := m.View()
					if got := lipgloss.Height(view); got > height {
						t.Fatalf("%d devices: view height %d exceeds %d:\n%s", i+1, got, height, view)
					}
					for _, line := range strings.Split(view, "\n") {
						if got := ansi.StringWidth(line); got > width {
							t.Fatalf("%d devices: line width %d exceeds %d: %q", i+1, got, width, line)
						}
					}
				}
			})
		}
	}
}
