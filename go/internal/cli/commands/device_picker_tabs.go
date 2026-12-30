package commands

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"

	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// Child messages are tagged so background commands keep updating the correct
// page after the user changes tabs.
type devicePickerMeshMsg struct {
	snapshot sessionbroker.OperatorDirectory
}

type devicePickerLocalMsg struct{ msg tea.Msg }
type devicePickerSimulatorMsg struct{ msg tea.Msg }
type devicePickerCloudMsg struct{ msg tea.Msg }
type devicePickerOrgMsg struct{ name string }

// devicePickerChoice is what the user picked, tagged by the tab that owned the
// selection. Tab is authoritative: a child keeps whatever it selected on an
// earlier visit, so checking payloads in a fixed order would let one tab's
// leftover beat the tab the user actually confirmed on.
type devicePickerChoice struct {
	Tab       devicePickerTab
	Local     *tui.PickerItem
	Simulator *simulatorChoice
	Cloud     *cloudpb.Asset
	CloudV2   *cloudpbv2.Asset
}

type devicePickerModel struct {
	purpose      devicePickerPurpose
	local        tui.PickerModel
	sim          simulatorPickerModel
	simStarted   bool
	chosen       devicePickerTab
	hasChosen    bool
	cloud        cloudDiscoverModel
	cloudAuth    *config.AuthConfig
	cloudOrg     string
	cloudStarted bool
	defaultOrg   int32
	active       devicePickerTab
	action       devicePickerAction
	enroll       *errDevicePickerEnroll
	cancelled    bool
	windowWidth  int
	windowHeight int
}

func newDevicePickerModel(ctx context.Context, local tui.PickerModel, auth *config.AuthConfig, defaultOrg int32, disableEnroll bool, active devicePickerTab) devicePickerModel {
	local.Searchable = true
	m := devicePickerModel{
		purpose: devicePickerPurposeFromContext(ctx), local: local,
		sim:          newSimulatorPickerModel(ctx),
		cloudAuth:    auth,
		cloudOrg:     agentdial.CachedCloudOrganizationName(auth),
		defaultOrg:   defaultOrg,
		active:       active,
		simStarted:   active == devicePickerSimulatorTab,
		cloudStarted: active == devicePickerCloudTab && auth != nil,
	}
	if auth != nil {
		m.cloud = newCloudDiscoverModel(ctx, auth, os.Getenv("WENDY_BROKER_URL"), false, true, nil)
	}
	if m.purpose == enrollmentPicker {
		m.local.Title = "Enroll a device (Wendy Lite needs USB)"
	}
	// The enroll shortcut is suppressed for commands that enroll the picked
	// device themselves (device enroll / cloud enroll-device); otherwise it
	// would enroll once here and again when the command runs.
	if auth != nil && !disableEnroll {
		// The request is shared across model copies. Enrollment needs the
		// terminal for its prompts, so only capture the row here; the caller
		// runs it after the picker and its discovery streams have stopped.
		m.enroll = &errDevicePickerEnroll{}
		enroll := m.enroll
		m.local.OnEnrollItem = func(item tui.PickerItem) (string, bool) {
			entry, ok := item.Value.(*pickerEntry)
			if !ok || entry == nil || entry.mergedDevice == nil || entry.mergedDevice.LAN == nil {
				return "Enrollment requires a WendyOS LAN or USB network connection.", false
			}
			enroll.item = &item
			return "", true
		}
	}
	return m
}

func tagDevicePickerCmd(cmd tea.Cmd, tab devicePickerTab) tea.Cmd {
	if cmd == nil {
		return nil
	}
	return func() tea.Msg {
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			tagged := make(tea.BatchMsg, 0, len(batch))
			for _, child := range batch {
				tagged = append(tagged, tagDevicePickerCmd(child, tab))
			}
			return tagged
		}
		switch tab {
		case devicePickerCloudTab:
			return devicePickerCloudMsg{msg: msg}
		case devicePickerSimulatorTab:
			return devicePickerSimulatorMsg{msg: msg}
		default:
			return devicePickerLocalMsg{msg: msg}
		}
	}
}

func (m devicePickerModel) Init() tea.Cmd {
	local := tagDevicePickerCmd(m.local.Init(), devicePickerLocalTab)
	if m.cloudStarted {
		return tea.Batch(local, m.startCloudCmd())
	}
	if m.simStarted {
		return tea.Batch(local, m.startSimulatorCmd())
	}
	return local
}

func (m devicePickerModel) startSimulatorCmd() tea.Cmd {
	return tagDevicePickerCmd(m.sim.Init(), devicePickerSimulatorTab)
}

func (m devicePickerModel) startCloudCmd() tea.Cmd {
	if m.cloudAuth == nil {
		return nil
	}
	return tea.Batch(
		tagDevicePickerCmd(m.cloud.Init(), devicePickerCloudTab),
		m.loadOrgNameCmd(),
	)
}

func (m devicePickerModel) loadOrgNameCmd() tea.Cmd {
	ctx := m.cloud.ctx
	// Snapshot before the batch starts: device scanning can refresh the live
	// session concurrently with this display-only lookup.
	var auth *config.AuthConfig
	if m.cloudAuth != nil {
		copy := *m.cloudAuth
		copy.Certificates = append([]config.CertificateInfo(nil), m.cloudAuth.Certificates...)
		auth = &copy
	}
	return func() tea.Msg { return devicePickerOrgMsg{name: cloudOrganizationName(ctx, auth)} }
}

func (m devicePickerModel) updateLocal(msg tea.Msg) (devicePickerModel, tea.Cmd) {
	if batch, ok := msg.(tui.PickerAddMsg); ok && m.purpose == enrollmentPicker {
		batch.Items = enrollmentPickerItems(batch.Items)
		msg = batch
	}
	updated, cmd := m.local.Update(msg)
	m.local = updated.(tui.PickerModel)
	if m.enroll != nil && m.enroll.item != nil {
		m.action = devicePickerEnroll
		return m, tea.Quit
	}
	if m.local.Selected() != nil {
		m.chosen, m.hasChosen = devicePickerLocalTab, true
		return m, tea.Quit
	}
	if m.local.Cancelled() {
		m.cancelled = true
		return m, tea.Quit
	}
	return m, tagDevicePickerCmd(cmd, devicePickerLocalTab)
}

func (m devicePickerModel) updateSimulator(msg tea.Msg) (devicePickerModel, tea.Cmd) {
	updated, cmd := m.sim.Update(msg)
	m.sim = updated
	if m.sim.selected() != nil {
		m.chosen, m.hasChosen = devicePickerSimulatorTab, true
		return m, tea.Quit
	}
	if m.sim.cancelled() {
		m.cancelled = true
		return m, tea.Quit
	}
	return m, tagDevicePickerCmd(cmd, devicePickerSimulatorTab)
}

func (m devicePickerModel) updateCloud(msg tea.Msg) (devicePickerModel, tea.Cmd) {
	if scan, ok := msg.(cloudScanMsg); ok && m.purpose == enrollmentPicker {
		scan.devices = slices.DeleteFunc(slices.Clone(scan.devices), cloudDiscoveryDevice.isLite)
		msg = scan
	}
	updated, cmd := m.cloud.Update(msg)
	m.cloud = updated.(cloudDiscoverModel)
	if m.cloud.selected != nil || m.cloud.selectedV2 != nil {
		m.chosen, m.hasChosen = devicePickerCloudTab, true
		return m, tea.Quit
	}
	if m.cloud.quitting {
		m.cancelled = true
		return m, tea.Quit
	}
	return m, tagDevicePickerCmd(cmd, devicePickerCloudTab)
}

func (m devicePickerModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case devicePickerMeshMsg:
		return reconcileMeshPicker(m, msg.snapshot)
	case devicePickerLocalMsg:
		return m.updateLocal(msg.msg)
	case devicePickerSimulatorMsg:
		return m.updateSimulator(msg.msg)
	case devicePickerCloudMsg:
		if m.cloudAuth == nil {
			return m, nil
		}
		return m.updateCloud(msg.msg)
	case devicePickerOrgMsg:
		if msg.name != "" {
			m.cloudOrg = msg.name
		}
		return m, nil
	case tea.WindowSizeMsg:
		m.windowWidth = msg.Width
		m.windowHeight = msg.Height
		msg.Height = max(1, msg.Height-strings.Count(m.header(), "\n")-2)
		var cmds []tea.Cmd
		local, localCmd := m.updateLocal(msg)
		m = local
		cmds = append(cmds, localCmd)
		sim, simCmd := m.updateSimulator(msg)
		m = sim
		cmds = append(cmds, simCmd)
		// Accumulated rather than early-returned: the old shape bailed out
		// before the second child when there was no cloud auth, which would
		// leave the simulator table unsized.
		if m.cloudAuth != nil {
			msg.Height = max(1, msg.Height-2) // organization label and separator
			cloud, cloudCmd := m.updateCloud(msg)
			m = cloud
			cmds = append(cmds, cloudCmd)
		}
		return m, tea.Batch(cmds...)
	case tea.KeyMsg:
		switch msg.String() {
		case "tab", "shift+tab":
			m.active = cycleTab(m.tabOrder(), m.active, tabCycleDelta(msg.String()))
			// Latched rather than keyed off "arrived from Local": with
			// wrap-around, Cloud is reachable from either neighbour and
			// discovery must still start exactly once.
			if m.active == devicePickerCloudTab && m.cloudAuth != nil && !m.cloudStarted {
				m.cloudStarted = true
				return m, m.startCloudCmd()
			}
			if m.active == devicePickerSimulatorTab && !m.simStarted {
				m.simStarted = true
				return m, m.startSimulatorCmd()
			}
			return m, nil
		case "o":
			if m.active == devicePickerCloudTab && m.cloudAuth != nil && !m.cloud.search.Editing() {
				m.action = devicePickerSwitchOrg
				return m, tea.Quit
			}
		case "enter":
			if m.active == devicePickerCloudTab && m.cloudAuth == nil {
				m.action = devicePickerLogin
				return m, tea.Quit
			}
		case "q", "esc", "ctrl+c":
			if m.active == devicePickerCloudTab && m.cloudAuth == nil {
				m.cancelled = true
				return m, tea.Quit
			}
		}

		switch m.active {
		case devicePickerCloudTab:
			if m.cloudAuth == nil {
				return m, nil
			}
			return m.updateCloud(msg)
		case devicePickerSimulatorTab:
			return m.updateSimulator(msg)
		default:
			return m.updateLocal(msg)
		}
	}
	return m, nil
}

var (
	devicePickerTabActive   = lipgloss.NewStyle().Bold(true).Underline(true).Foreground(tui.ColorPrimary)
	devicePickerTabInactive = lipgloss.NewStyle().Foreground(tui.ColorDim)
	devicePickerOrgStyle    = lipgloss.NewStyle().Foreground(tui.ColorDim)
)

func (m devicePickerModel) View() string {
	view := strings.TrimRight(m.viewContent(), "\n")
	if m.windowHeight > 0 {
		// Warnings and status messages can grow between resize events. Give
		// their rows back to the table before clipping the complete frame.
		if excess := lipgloss.Height(view) - m.windowHeight; excess > 0 && m.active == devicePickerCloudTab && m.cloudAuth != nil {
			m.cloud.table.SetHeight(max(2, m.cloud.table.Height()-excess))
			view = strings.TrimRight(m.viewContent(), "\n")
		}
	}
	return tui.FitView(tui.CropANSIView(view, 0, m.windowWidth), m.windowHeight)
}

// header is the purpose banner, collapsed when it would crowd out the table.
// The 2 rows are the tab strip and the blank line under it.
func (m devicePickerModel) header() string {
	return m.purpose.fittedHeader(m.windowWidth, m.windowHeight, 2)
}

func (m devicePickerModel) viewContent() string {
	if m.cancelled || m.action != devicePickerNoAction || m.hasChosen {
		return ""
	}

	header := m.header() + deviceTabsHeader(m.active, m.tabOrder(), m.windowWidth)

	switch m.active {
	case devicePickerLocalTab:
		return header + "\n\n" + m.local.View()
	case devicePickerSimulatorTab:
		return header + "\n\n" + m.sim.View()
	}

	var body strings.Builder
	body.WriteString(header)
	body.WriteString("\n\n")
	if m.cloudAuth == nil {
		body.WriteString("Select a cloud device\n")
		body.WriteString(devicePickerOrgStyle.Render("  ☐  Wendy Cloud login   Not logged in"))
		body.WriteString("\n")
		body.WriteString(devicePickerOrgStyle.Render("  enter log in, tab nearby, q quit"))
		body.WriteString("\n")
		return body.String()
	}

	body.WriteString(devicePickerOrgStyle.Render(m.cloud.orgLabel(m.cloudOrg, m.defaultOrg)))
	body.WriteString("\n\n")
	body.WriteString(m.cloud.View())
	return body.String()
}

func (m cloudDiscoverModel) orgLabel(name string, defaultOrg int32) string {
	auth := m.auth
	shortcut := "  (o switch)"
	if m.search.Editing() {
		shortcut = ""
	}
	if auth != nil && len(auth.Certificates) > 0 {
		if tenant := auth.Certificates[0].TenantUUID(); tenant != "" {
			if name != "" {
				return "Organization: " + name + shortcut
			}
			return "Organization: " + tenant + shortcut
		}
	}
	orgID := cloudAuthOrgID(auth)
	label := fmt.Sprintf("Organization: org %d", orgID)
	if name != "" {
		label = fmt.Sprintf("Organization: %s", name)
	}
	if orgID != 0 && orgID == defaultOrg {
		label += "  ✦ default"
	}
	return label + shortcut
}

// choice reports the confirmed selection. ok is false when the picker exited
// without one: cancelled, or quit to log in or switch org.
func (m devicePickerModel) choice() (devicePickerChoice, bool) {
	if !m.hasChosen || m.cancelled || m.action != devicePickerNoAction {
		return devicePickerChoice{}, false
	}
	c := devicePickerChoice{Tab: m.chosen}
	switch m.chosen {
	case devicePickerSimulatorTab:
		c.Simulator = m.sim.selected()
	case devicePickerCloudTab:
		c.Cloud = m.selectedCloud()
		c.CloudV2 = m.cloud.selectedV2
	default:
		c.Local = m.selectedLocal()
	}
	return c, true
}

func (m devicePickerModel) selectedLocal() *tui.PickerItem {
	return m.local.Selected()
}

func (m devicePickerModel) selectedCloud() *cloudpb.Asset {
	if m.cloudAuth == nil {
		return nil
	}
	return m.cloud.selected
}

func cloudAuthOrgID(auth *config.AuthConfig) int32 {
	if auth == nil || len(auth.Certificates) == 0 {
		return 0
	}
	return int32(auth.Certificates[0].OrganizationID)
}

// devicePickerInitialAuth chooses the persisted default session when possible.
// If the user has authenticated sessions but no default yet, the first valid
// session is still useful as the initial cloud page; the 'o' hotkey lets them
// switch and mark another session as default.
func devicePickerInitialAuth(cfg *config.Config) *config.AuthConfig {
	if cfg == nil || len(cfg.Auth) == 0 {
		return nil
	}
	if auth, err := config.ResolveAuth(cfg, "", nil); err == nil {
		return auth
	}
	for i := range cfg.Auth {
		if len(cfg.Auth[i].Certificates) > 0 {
			return &cfg.Auth[i]
		}
	}
	return nil
}

func (m devicePickerModel) tabOrder() []devicePickerTab {
	if m.purpose == buildHostPicker {
		return []devicePickerTab{devicePickerLocalTab, devicePickerCloudTab}
	}
	return deviceTabOrder()
}
