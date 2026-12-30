package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

func newTestDiscoverTabsModel(authOrg int, defaultOrg int32) discoverTabsModel {
	ctx := context.Background()
	local := newDiscoverModel(ctx, defaultOpts(), true)
	if authOrg == 0 {
		return newDiscoverTabsModel(ctx, local, nil, defaultOrg, devicePickerLocalTab)
	}
	return newDiscoverTabsModel(ctx, local, pickerAuth(authOrg), defaultOrg, devicePickerLocalTab)
}

func TestDiscoverTabsShowsLocalAndCloud(t *testing.T) {
	m := newTestDiscoverTabsModel(0, 0)
	view := m.View()
	for _, want := range []string{"Nearby", "Cloud", "tab switch", "Scanning for WendyOS devices"} {
		if !strings.Contains(view, want) {
			t.Fatalf("local discover view does not contain %q: %q", want, view)
		}
	}
}

// discoverTabTo presses Tab until the model lands on want, so a test that cares
// about one tab does not encode how many tabs precede it.
func discoverTabTo(t *testing.T, m discoverTabsModel, want devicePickerTab) (discoverTabsModel, tea.Cmd) {
	t.Helper()
	var cmd tea.Cmd
	for range len(deviceTabOrder()) {
		if m.active == want {
			return m, cmd
		}
		var updated tea.Model
		updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyTab})
		m = updated.(discoverTabsModel)
	}
	if m.active != want {
		t.Fatalf("never reached tab %v", want)
	}
	return m, cmd
}

func TestDiscoverTabsLoggedOutCloudOffersLogin(t *testing.T) {
	m := newTestDiscoverTabsModel(0, 0)
	m, _ = discoverTabTo(t, m, devicePickerCloudTab)

	view := m.View()
	for _, want := range []string{"Discover cloud devices", "Wendy Cloud login", "Not logged in"} {
		if !strings.Contains(view, want) {
			t.Fatalf("logged-out cloud discover view does not contain %q: %q", want, view)
		}
	}

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(discoverTabsModel)
	if cmd == nil || m.action != devicePickerLogin {
		t.Fatalf("login row result: cmd=%v action=%v", cmd != nil, m.action)
	}
}

func TestDiscoverTabsStartsCloudLazilyAndShowsDefaultOrg(t *testing.T) {
	m := newTestDiscoverTabsModel(7, 7)
	if m.cloudStarted {
		t.Fatal("cloud discovery started before visiting the Cloud tab")
	}

	m, cmd := discoverTabTo(t, m, devicePickerCloudTab)
	if cmd == nil || !m.cloudStarted {
		t.Fatalf("first Cloud visit: cmd=%v started=%v", cmd != nil, m.cloudStarted)
	}
	updated, _ := m.Update(discoverTabsOrgMsg{name: "Robotics"})
	m = updated.(discoverTabsModel)
	for _, want := range []string{"Organization: Robotics", "default", "o switch"} {
		if !strings.Contains(m.View(), want) {
			t.Fatalf("cloud discover view does not contain %q: %q", want, m.View())
		}
	}
}

func TestDiscoverTabsOrgSwitchHotkey(t *testing.T) {
	m := newTestDiscoverTabsModel(7, 7)
	m.active = devicePickerCloudTab

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'o'}})
	m = updated.(discoverTabsModel)
	if cmd == nil || m.action != devicePickerSwitchOrg {
		t.Fatalf("org switch result: cmd=%v action=%v", cmd != nil, m.action)
	}
}

func TestDiscoverTabsCloudRosterUsesCloudDiscoverDashboard(t *testing.T) {
	m := newTestDiscoverTabsModel(7, 7)
	m.active = devicePickerCloudTab
	asset := &cloudpb.Asset{Id: 42, Name: "cloud-pi"}

	updated, _ := m.Update(discoverTabsCloudMsg{msg: cloudScanMsg{assets: []*cloudpb.Asset{asset}}})
	m = updated.(discoverTabsModel)
	view := m.View()
	for _, want := range []string{"cloud-pi", "enter copy", "a copy all", "u update"} {
		if !strings.Contains(view, want) {
			t.Fatalf("cloud roster does not contain %q: %q", want, view)
		}
	}
}

func TestTagDiscoverTabsCmdPreservesBatchChildren(t *testing.T) {
	cmd := tagDiscoverTabsCmd(tea.Batch(
		func() tea.Msg { return "first" },
		func() tea.Msg { return "second" },
	), devicePickerLocalTab)
	batch, ok := cmd().(tea.BatchMsg)
	if !ok {
		t.Fatalf("tagged batch returned unexpected message type")
	}
	if len(batch) != 2 {
		t.Fatalf("tagged batch children = %d, want 2", len(batch))
	}
	for i, child := range batch {
		msg, ok := child().(discoverTabsLocalMsg)
		if !ok {
			t.Fatalf("child %d returned unexpected message type", i)
		}
		if msg.msg == nil {
			t.Fatalf("child %d lost its payload", i)
		}
	}
}

func TestDiscoverTabsShowsTheSimulatorTab(t *testing.T) {
	// The Simulator tab is the only surface that lists a STOPPED VM: a Local
	// tab row needs an answering agent, so a VM that is off or still booting
	// never appears there.
	m := newTestDiscoverTabsModel(0, 0)
	if view := m.View(); !strings.Contains(view, "Simulator") {
		t.Errorf("discover header = %q, want a Simulator tab", view)
	}
	m, _ = discoverTabTo(t, m, devicePickerSimulatorTab)
	view := m.View()
	if !strings.Contains(view, "enter copies a running simulator's address") {
		t.Errorf("simulator tab view = %q, want the copy hint", view)
	}
	// The footer used to send people to 'wendy vm start', which fails on a
	// host that already holds the default port. s is the way in now.
	if strings.Contains(view, "vm start") || !strings.Contains(view, "press s to start") {
		t.Errorf("simulator tab view = %q, want it to name the s key", view)
	}
}

func TestCopySimulatorAddressExplainsWhatItCannotCopy(t *testing.T) {
	// Points at the key, not the command: c creates one right here now.
	if got := copySimulatorAddress(&simulatorChoice{Name: "sim", Create: true}); !strings.Contains(got, "press c") {
		t.Errorf("create row = %q, want it to point at the c key", got)
	}
	// Likewise s starts it right here.
	if got := copySimulatorAddress(&simulatorChoice{Name: "sim"}); !strings.Contains(got, "press s") {
		t.Errorf("stopped VM = %q, want it to point at the s key", got)
	}
}

func TestDiscoverSimulatorStartLeavesTheViewToBootTheVM(t *testing.T) {
	// The boot and the first robot build draw their own progress, so s must
	// quit the TUI and hand the VM's name to the discover loop, as c does.
	saved := vmStatusFn
	vmStatusFn = func(name string) (vm.Status, error) { return stoppedVM(name, ""), nil }
	t.Cleanup(func() { vmStatusFn = saved })

	m := newTestDiscoverTabsModel(0, 0)
	m, _ = discoverTabTo(t, m, devicePickerSimulatorTab)
	updated, _ := m.Update(discoverTabsSimulatorMsg{msg: simulatorVMsMsg{vms: []vm.Status{stoppedVM("sim", "")}}})
	m = updated.(discoverTabsModel)

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	m = updated.(discoverTabsModel)
	if cmd == nil || m.action != devicePickerStartVM || m.startVMName != "sim" {
		t.Fatalf("s on a stopped VM: cmd=%v action=%v name=%q, want a quit to start sim", cmd != nil, m.action, m.startVMName)
	}
	if m.cancelled {
		t.Fatal("starting a VM was reported as cancelling discover")
	}
}

func TestDiscoverSimulatorStartIgnoresARunningVM(t *testing.T) {
	saved := vmStatusFn
	vmStatusFn = func(name string) (vm.Status, error) { return runningVM(name, vm.NetUser, 50053), nil }
	t.Cleanup(func() { vmStatusFn = saved })

	m := newTestDiscoverTabsModel(0, 0)
	m, _ = discoverTabTo(t, m, devicePickerSimulatorTab)
	updated, _ := m.Update(discoverTabsSimulatorMsg{msg: simulatorVMsMsg{vms: []vm.Status{runningVM("sim", vm.NetUser, 50053)}}})
	m = updated.(discoverTabsModel)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	m = updated.(discoverTabsModel)
	if m.action != devicePickerNoAction || !strings.Contains(m.View(), "sim is already running") {
		t.Fatalf("s on a running VM: action=%v view=%q", m.action, m.View())
	}
}

func TestDiscoverReopensOnTheSimulatorTabWithTheStartOutcome(t *testing.T) {
	ctx := context.Background()
	m := newDiscoverTabsModel(ctx, newDiscoverModel(ctx, defaultOpts(), true), nil, 0, devicePickerSimulatorTab).
		withSimulatorFlash(simulatorStartOutcome("sim", errors.New("port forward failed\nlast console output:\n  boom")))
	updated, _ := m.Update(discoverTabsSimulatorMsg{msg: simulatorVMsMsg{vms: []vm.Status{stoppedVM("sim", "")}}})
	view := updated.(discoverTabsModel).View()
	if !strings.Contains(view, "Could not start sim: port forward failed") {
		t.Fatalf("reopened tab does not show the failure: %q", view)
	}
	if strings.Contains(view, "boom") {
		t.Fatalf("the one-line status carried the multi-line console tail: %q", view)
	}
}

func TestSimulatorStartOutcome(t *testing.T) {
	if got := simulatorStartOutcome("sim", nil); got.isErr || got.msg != "Started sim." {
		t.Errorf("success = %+v", got)
	}
	for _, err := range []error{ErrUserCancelled, tui.ErrCancelled, fmt.Errorf("waiting: %w", context.Canceled)} {
		if got := simulatorStartOutcome("sim", err); got.isErr || !strings.Contains(got.msg, "cancelled") {
			t.Errorf("cancel %v = %+v, want a plain cancelled note", err, got)
		}
	}
	got := simulatorStartOutcome("sim", errors.New("no free port\nmore detail"))
	if !got.isErr || !strings.HasPrefix(got.msg, "Could not start sim: no free port") || !strings.Contains(got.msg, "printed when you quit") {
		t.Errorf("failure = %+v", got)
	}
}

func TestStartSimulatorConnectsLikeTheDeviceFlagAndLetsGo(t *testing.T) {
	// s does what --device vm:<name> does (boot, agent wait, first robot build)
	// and then drops the connection: discover lists devices, it holds none.
	saved := connectSimulatorChoiceFn
	t.Cleanup(func() { connectSimulatorChoiceFn = saved })
	var got *simulatorChoice
	var suppressed bool
	closed := &closeRecorder{}
	connectSimulatorChoiceFn = func(_ context.Context, choice *simulatorChoice, suppressUpdateCheck bool) (*SelectedDevice, error) {
		got, suppressed = choice, suppressUpdateCheck
		return &SelectedDevice{Agent: &grpcclient.AgentConnection{ExtraClosers: []io.Closer{closed}}}, nil
	}
	if err := startSimulatorFn(context.Background(), "sim"); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Name != "sim" || got.Create || suppressed {
		t.Fatalf("connected with %+v (suppress=%t), want the --device vm:sim path", got, suppressed)
	}
	if !closed.closed {
		t.Fatal("the agent connection was left open")
	}

	connectSimulatorChoiceFn = func(context.Context, *simulatorChoice, bool) (*SelectedDevice, error) {
		return nil, errors.New("boot failed")
	}
	if err := startSimulatorFn(context.Background(), "sim"); err == nil || err.Error() != "boot failed" {
		t.Fatalf("err = %v, want the boot failure passed through", err)
	}
}

type closeRecorder struct{ closed bool }

func (c *closeRecorder) Close() error { c.closed = true; return nil }

func TestDiscoverOpensOnTheRequestedTab(t *testing.T) {
	t.Run("cloud", func(t *testing.T) {
		ctx := context.Background()
		auth := discoveryV2Auth(t, 2, false)
		m := newDiscoverTabsModel(ctx, newDiscoverModel(ctx, defaultOpts(), true), auth, 0, devicePickerCloudTab)
		if m.active != devicePickerCloudTab || !m.cloudStarted {
			t.Fatal("reopening the Cloud tab must start cloud discovery")
		}
		initial := m.Init()().(tea.BatchMsg)
		cloud := initial[1]().(tea.BatchMsg)
		updated, _ := m.Update(cloud[0]())
		m = updated.(discoverTabsModel)
		if m.cloud.err != nil || len(m.cloud.devices) != 2 || !strings.Contains(m.View(), "online-device") {
			t.Fatalf("reopened Cloud tab did not load devices: %s", m.View())
		}
		m, _ = discoverTabTo(t, m, devicePickerLocalTab)
		_, cmd := discoverTabTo(t, m, devicePickerCloudTab)
		if cmd != nil {
			t.Fatal("revisiting Cloud started discovery twice")
		}
	})
	// Creating a VM leaves and re-enters this view. Coming back on Local drops
	// the user somewhere they did not ask to be, with no sign the create ran.
	ctx := context.Background()
	m := newDiscoverTabsModel(ctx, newDiscoverModel(ctx, defaultOpts(), true), nil, 0, devicePickerSimulatorTab)
	if m.active != devicePickerSimulatorTab {
		t.Errorf("active = %v, want the Simulator tab", m.active)
	}
	// The list polls only from the first time its tab is shown, so opening
	// straight onto it has to start that up front or the table stays empty.
	if !m.simStarted {
		t.Error("opening on the Simulator tab did not start its polling")
	}
	stubVMStatuses(t, stoppedVM("created", "test"))
	// Execute the actual initial simulator commands, not just the flag which
	// previously claimed polling had started without scheduling anything.
	batch, ok := m.Init()().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatal("Init must schedule local and simulator initialization")
	}
	var found bool
	var walk func(tea.Cmd)
	walk = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		switch msg := cmd().(type) {
		case tea.BatchMsg:
			for _, child := range msg {
				walk(child)
			}
		case discoverTabsSimulatorMsg:
			if rows, ok := msg.msg.(simulatorVMsMsg); ok {
				found = true
				if len(rows.vms) != 1 || rows.vms[0].Name != "created" {
					t.Fatalf("wrong initial rows: %+v", rows)
				}
				updated, next := m.Update(msg)
				if next == nil || !strings.Contains(updated.View(), "created") {
					t.Fatal("initial rows did not render/schedule refresh")
				}
			}
		}
	}
	walk(batch[1])
	if !found {
		t.Fatal("Init did not poll simulator store")
	}
}

func TestDiscoverStillDefaultsToLocal(t *testing.T) {
	m := newTestDiscoverTabsModel(0, 0)
	if m.active != devicePickerLocalTab {
		t.Errorf("active = %v, want Local", m.active)
	}
	if m.simStarted {
		t.Error("the simulator poll started before its tab was ever shown")
	}
}

func TestDiscoverKeepsScanningWhenSimulatorNeedsForegroundStart(t *testing.T) {
	setTempConfig(t, &config.Config{})
	saved := vmDetachSupportedFn
	vmDetachSupportedFn = func() bool { return false }
	t.Cleanup(func() { vmDetachSupportedFn = saved })
	for _, existing := range [][]vm.Status{nil, {stoppedVM("sim", "test")}} {
		m := newTestDiscoverTabsModel(0, 0)
		updated, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
		m = updated.(discoverTabsModel)
		m, _ = discoverTabTo(t, m, devicePickerSimulatorTab)
		m, _ = m.updateSimulator(simulatorVMsMsg{vms: existing})
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
		m = updated.(discoverTabsModel)
		if m.action != devicePickerNoAction || m.cancelled || m.sim.createRequested() {
			t.Fatal("unsupported simulator creation closed discovery")
		}
		name := nextSimulatorName(existing)
		view := strings.Join(strings.Fields(ansi.Strip(m.View())), " ")
		for _, want := range []string{"wendy vm create " + name + " --profile generic", "wendy vm start " + name, "separate terminal and keep it open", "Local app builds, managed robot simulators, and automatic port forwarding require macOS or Linux", "on Windows, run Wendy inside WSL2"} {
			if !strings.Contains(view, want) {
				t.Errorf("discovery view = %q, missing %q", view, want)
			}
		}
		m, _ = discoverTabTo(t, m, devicePickerLocalTab)
		if m.cancelled || !strings.Contains(m.View(), "Scanning for WendyOS devices") {
			t.Fatal("nearby discovery did not remain available")
		}
	}
}

func TestDiscoverSimulatorGuidanceFitsPopulatedTerminal(t *testing.T) {
	setTempConfig(t, &config.Config{})
	saved := vmDetachSupportedFn
	vmDetachSupportedFn = func() bool { return false }
	t.Cleanup(func() { vmDetachSupportedFn = saved })
	var existing []vm.Status
	for i := range 30 {
		existing = append(existing, stoppedVM(fmt.Sprintf("sim-%02d", i), "test"))
	}
	for _, size := range []tea.WindowSizeMsg{{Width: 80, Height: 24}, {Width: 60, Height: 20}} {
		t.Run(fmt.Sprintf("%dx%d", size.Width, size.Height), func(t *testing.T) {
			m := newTestDiscoverTabsModel(0, 0)
			updated, _ := m.Update(size)
			m = updated.(discoverTabsModel)
			m, _ = discoverTabTo(t, m, devicePickerSimulatorTab)
			m, _ = m.updateSimulator(simulatorVMsMsg{vms: existing})
			m.sim.picker.FocusItem("vm:sim-29")
			updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
			m = updated.(discoverTabsModel)
			view := ansi.Strip(m.View())
			if height := lipgloss.Height(view); height > size.Height {
				t.Errorf("view height = %d, terminal height = %d:\n%s", height, size.Height, view)
			}
			for _, line := range strings.Split(view, "\n") {
				if width := lipgloss.Width(line); width > size.Width {
					t.Errorf("view line width = %d, terminal width = %d: %q", width, size.Width, line)
				}
			}
			text := strings.Join(strings.Fields(view), " ")
			for _, want := range []string{"Nearby | Simulator | Cloud", "sim-29", simulatorForegroundHint("sim", true)} {
				if !strings.Contains(text, want) {
					t.Errorf("populated discovery view is missing %q:\n%s", want, view)
				}
			}
		})
	}
}
