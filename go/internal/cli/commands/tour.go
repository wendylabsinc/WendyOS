//go:build darwin || linux || windows

package commands

import (
	"context"
	"errors"
	"fmt"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"

	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/analytics"
	"github.com/wendylabsinc/wendy/go/internal/shared/bootcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

// ─── phases ──────────────────────────────────────────────────────────────────

type tourPhase int

const (
	phaseWelcome              tourPhase = iota
	phaseLoadDevices                    // spinner while fetching manifest
	phaseDeviceList                     // arrow-key device picker
	phaseOSInstalled                    // "Is WendyOS installed?" (supported devices)
	phaseExistingDeviceScan             // spinner while scanning for already-running devices
	phaseExistingDevicePicker           // pick a discovered device from the list
	phaseEnterHostname                  // ask hostname for "Other Linux" apt path
	phaseAptInstall                     // apt install instructions
	phaseStorageGuide                   // NVMe vs SD guide
	phaseDriveWait                      // refreshing drive table
	phaseDeviceName                     // text input for device name
	phaseWifiDetect                     // async: detect current SSID
	phaseWifiQuestion                   // "Use [SSID]?" or options menu
	phaseWifiScanLoading                // spinner while scanning nearby networks
	phaseWifiNetworkPicker              // pick from scanned networks
	phaseWifiPassword                   // enter password for detected/chosen SSID
	phaseWifiManualSSID                 // enter SSID manually
	phaseReadyToInstall                 // summary before install
	phaseInstalling                     // tea.ExecProcess running wendy os install
	phaseBootInstructions               // how to boot the device
	phaseDiscovering                    // poll mDNS for target device name
	phaseDeviceFound                    // device came online
	phaseCreateProjectPrompt            // "Deploy a sample app?"
	phaseTemplateLoading                // fetching template list
	phaseTemplatePicker                 // pick a template
	phaseTemplateDownloading            // downloading selected template
	phaseCreateProject                  // write project files
	phaseRunProject                     // tea.ExecProcess running wendy run
	phaseAICheck                        // check claude/codex installation
	phaseAIMCPSetup                     // offer to configure wendy MCP server
	phaseCompletions                    // offer to install shell completions
	phaseCloud                          // cloud ready message
	phaseDone                           // quit
	phaseError                          // error with restart hint
	phaseNativeInstall                  // board-specific recovery installer
	phaseSampleReadiness                // bounded health check after detached deploy
)

// ─── messages ────────────────────────────────────────────────────────────────

type (
	tourDevicesLoadedMsg struct {
		devices []deviceInfo
		err     error
	}
	tourLANScanDoneMsg struct {
		devices []models.LANDevice
		err     error
	}
	tourWifiDetectedMsg struct{ ssid, password string }
	tourWifiScanDoneMsg struct {
		networks []localWifiNetwork
		err      error
	}
	tourDriveRescanMsg    struct{}
	tourDiscoveryTickMsg  struct{}
	tourDiscoveryErrorMsg struct{ err error }
	tourDiscoveryFoundMsg struct{ addr, name string }
	tourOSInstallDoneMsg  struct {
		err    error
		native bool
	}
	tourRunDoneMsg       struct{ err error }
	tourSampleReadyMsg   struct{ err error }
	tourSampleCreatedMsg struct {
		path, id string
		err      error
	}
	tourAICheckDoneMsg           struct{ claudePath, codexPath string }
	tourMCPSetupDoneMsg          struct{ results []mcpSetupResult }
	tourCompletionInstallDoneMsg struct{ err error }
	tourTemplateFetchDoneMsg     struct {
		meta *repoMeta
		err  error
	}
	tourTemplateDownloadDoneMsg struct {
		files    map[string][]byte
		manifest *templateManifest
		err      error
	}
)

// ─── Python project templates ─────────────────────────────────────────────────

const tourWendyJSONTemplate = `{
    "appId": %q,
    "platform": "linux",
    "version": "1.0.0",
    "language": "python",
    "entitlements": [
        {
            "type": "network",
            "mode": "host"
        },
        {
            "type": "http",
            "port": 8000
        }
    ],
    "readiness": { "tcpSocket": { "port": 8000 } },
    "python": {
        "container": {
            "sourceRoot": "/app"
        }
    }
}
`

const tourAppPy = `#!/usr/bin/env python3
"""
Wendy Hello World — a simple HTTP server running on your edge device.
Edit this file and run 'wendy run' to redeploy instantly.
"""
from http.server import HTTPServer, BaseHTTPRequestHandler
import os, socket

class HelloHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        hostname = socket.gethostname()
        self.send_response(200)
        self.send_header("Content-type", "text/html; charset=utf-8")
        self.end_headers()
        self.wfile.write(f"""<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<title>Hello from {hostname}</title>
<style>
  body {{ font-family: sans-serif; max-width: 600px; margin: 4rem auto; text-align: center }}
  h1 {{ color: #10b981 }}
  code {{ background: #f0fdf4; padding: .2rem .4rem; border-radius: .25rem }}
</style></head>
<body>
  <h1>Hello from {hostname}!</h1>
  <p>Your Wendy edge device is running.</p>
  <p>Edit <code>app.py</code> and run <code>wendy run</code> to redeploy.</p>
</body></html>""".encode())

    def log_message(self, fmt, *args):
        print(f"[{self.date_time_string()}] {fmt % args}", flush=True)

if __name__ == "__main__":
    port = int(os.environ.get("PORT", 8000))
    addr = ("0.0.0.0", port)
    print(f"Serving on http://0.0.0.0:{port}", flush=True)
    HTTPServer(addr, HelloHandler).serve_forever()
`

const tourDockerfile = `FROM python:3.11-slim
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY app.py .
EXPOSE 8000
ENV PORT=8000
CMD ["python", "app.py"]
`

const tourRequirements = "debugpy\n"

// ─── model ───────────────────────────────────────────────────────────────────

type tourWizardModel struct {
	ctx              context.Context
	discoveryStarted time.Time
	installedByTour  bool
	diagnosticStep   string
	// root is the root cobra command, used to generate completion scripts
	// in-process when installing shell completions.
	root *cobra.Command

	phase  tourPhase
	width  int
	height int
	err    error

	// device picker
	devices      []deviceInfo
	deviceCursor int
	selected     *deviceInfo // nil = Other Linux
	useNVMe      bool

	// drive table
	drives      []drive
	driveCursor int
	selDrive    *drive

	// embedded text input (reused across input phases)
	input    textinput.Model
	inputVal string
	inputErr error

	// existing-device scan (pre-installed path)
	lanDevices []models.LANDevice
	lanCursor  int

	// WiFi
	detectedSSID string
	detectedPass string
	wifiSSID     string
	wifiPass     string
	menuCursor   int                // options menu cursor
	scanNetworks []localWifiNetwork // results from scanLocalWifiNetworks
	scanCursor   int

	// device name
	deviceName string

	// hostname for "already installed" / apt path
	hostname string

	// discovery
	targetName string // DisplayName to match
	foundAddr  string
	foundName  string

	// project
	projectPath string
	projectID   string
	// projectBaseDir is the parent directory sample projects are scaffolded
	// into. Empty means the default (~/Documents, via resolveProjectBaseDir);
	// tests set it to a temp dir so the tour never writes to the real home.
	projectBaseDir string

	// template picker
	repoMeta         *repoMeta
	templateItems    []repoMetaTemplate
	templateCursor   int
	selectedTemplate string
	templateFiles    map[string][]byte
	templateManifest *templateManifest

	// AI tools
	claudePath     string
	codexPath      string
	mcpSetupResult []mcpSetupResult
}

func newTourWizardModel() tourWizardModel {
	ti := textinput.New()
	ti.CharLimit = 128
	ti.Width = 48
	ti.PromptStyle = lipgloss.NewStyle().Foreground(tui.ColorPrimary)
	ti.Cursor.Style = lipgloss.NewStyle().Foreground(tui.ColorPrimary)
	return tourWizardModel{input: ti, ctx: context.Background()}
}

// ─── styles ───────────────────────────────────────────────────────────────────

var (
	wizTitleStyle    = lipgloss.NewStyle().Bold(true).Foreground(tui.ColorPrimary)
	wizSubStyle      = lipgloss.NewStyle().Foreground(tui.ColorDim)
	wizBodyStyle     = lipgloss.NewStyle()
	wizCodeStyle     = lipgloss.NewStyle().Foreground(tui.Emerald300).Bold(true)
	wizHintStyle     = lipgloss.NewStyle().Foreground(tui.ColorDim)
	wizNoticeStyle   = lipgloss.NewStyle().Foreground(tui.ColorNotice)
	wizSuccessStyle  = lipgloss.NewStyle().Foreground(tui.ColorPrimary).Bold(true)
	wizSelectedStyle = lipgloss.NewStyle().Foreground(tui.ColorSelectedFg).Background(tui.ColorSelectedBg).Padding(0, 1)
	wizNormalStyle   = lipgloss.NewStyle().Foreground(tui.ColorDim).Padding(0, 1)
	wizErrorStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("#ef4444")).Bold(true)
	wizBorderStyle   = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(tui.ColorBorder).
				Padding(1, 3)
)

// ─── Init / Update / View ─────────────────────────────────────────────────────

func (m tourWizardModel) Init() tea.Cmd {
	return nil
}

func (m tourWizardModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) { //nolint:cyclop
	// Preserve the phase that failed while the error screen receives redraws.
	if m.phase != phaseError {
		m.diagnosticStep = tourPhaseDiagnosticStep(m.phase)
	}
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case tourDevicesLoadedMsg:
		if msg.err != nil {
			m.err = msg.err
			m.phase = phaseError
			return m, nil
		}
		m.devices = msg.devices
		m.phase = phaseDeviceList
		return m, nil

	case tourLANScanDoneMsg:
		if msg.err != nil {
			m.err = msg.err
			m.phase = phaseError
			return m, nil
		}
		m.lanDevices = msg.devices
		m.lanCursor = 0
		m.phase = phaseExistingDevicePicker
		return m, nil

	case tourWifiDetectedMsg:
		m.detectedSSID = msg.ssid
		m.detectedPass = msg.password
		m.phase = phaseWifiQuestion
		m.menuCursor = 0
		return m, nil

	case tourWifiScanDoneMsg:
		if msg.err != nil {
			m.err = msg.err
			m.phase = phaseError
			return m, nil
		}
		m.scanNetworks = msg.networks
		m.scanCursor = 0
		m.phase = phaseWifiNetworkPicker
		return m, nil

	case tourDriveRescanMsg:
		if m.phase == phaseDriveWait {
			drives, err := listExternalDrives()
			if err != nil {
				m.err = err
				m.phase = phaseError
				return m, nil
			}
			m.drives = drives
			return m, rescanDrivesAfter(2 * time.Second)
		}
		return m, nil

	case tourDiscoveryTickMsg:
		if m.phase == phaseDiscovering {
			if m.discoveryStarted.IsZero() {
				// The first tick arrives after USB setup and any sudo prompt.
				m.discoveryStarted = time.Now()
			}
			return m, m.cmdDiscoveryCheck()
		}
		return m, nil
	case tourDiscoveryErrorMsg:
		m.err = msg.err
		m.phase = phaseError
		return m, nil

	case tourDiscoveryFoundMsg:
		m.foundAddr = msg.addr
		m.foundName = msg.name
		m.phase = phaseDeviceFound
		return m, nil

	case tourOSInstallDoneMsg:
		if msg.err != nil {
			m.err = msg.err
			m.phase = phaseError
			return m, nil
		}
		m.installedByTour = true
		if msg.native {
			m.phase = phaseExistingDeviceScan
			return m, scanLANDevicesCmd()
		}
		m.phase = phaseBootInstructions
		return m, nil

	case tourRunDoneMsg:
		if msg.err != nil {
			m.err = msg.err
			m.phase = phaseError
			return m, nil
		}
		m.phase = phaseSampleReadiness
		return m, m.cmdSampleReadiness()
	case tourSampleReadyMsg:
		if msg.err != nil {
			m.err = msg.err
			m.phase = phaseError
		} else {
			m.phase = phaseCloud
		}
		return m, nil
	case tourSampleCreatedMsg:
		if msg.err != nil {
			m.err = msg.err
			m.phase = phaseError
			return m, nil
		}
		m.projectPath, m.projectID = msg.path, msg.id
		tourStage(m.ctx, "physical", "project_ready", "completed", nil, "project")
		m.phase = phaseCreateProject
		return m, nil

	case tourAICheckDoneMsg:
		m.claudePath = msg.claudePath
		m.codexPath = msg.codexPath
		if m.claudePath != "" || m.codexPath != "" {
			m.phase = phaseAICheck
			return m, nil
		}
		// No AI CLI installed — skip the AI step entirely.
		return m.advanceToDeviceSetup()

	case tourCompletionInstallDoneMsg:
		// Shell completions are optional: whether the install succeeded or
		// failed (its own output already surfaced any error), continue on to
		// device discovery.
		m.phase = phaseLoadDevices
		return m, loadDevicesCmd()

	case tourMCPSetupDoneMsg:
		m.mcpSetupResult = msg.results
		m.phase = phaseAIMCPSetup
		return m, nil

	case tourTemplateFetchDoneMsg:
		if msg.err != nil {
			// Fall back to built-in Python project on fetch error.
			if err := m.createPythonProject(); err != nil {
				m.err = err
				m.phase = phaseError
				return m, nil
			}
			m.phase = phaseCreateProject
			return m, nil
		}
		m.repoMeta = msg.meta
		m.templateItems = nil
		for _, t := range msg.meta.Templates {
			if templateTargetMatch(t, targetWendyOS) {
				m.templateItems = append(m.templateItems, t)
			}
		}
		m.templateCursor = 0
		m.phase = phaseTemplatePicker
		return m, nil

	case tourTemplateDownloadDoneMsg:
		if msg.err != nil {
			// Fall back to built-in Python project on download error.
			if err := m.createPythonProject(); err != nil {
				m.err = err
				m.phase = phaseError
				return m, nil
			}
			m.phase = phaseCreateProject
			return m, nil
		}
		m.templateFiles = msg.files
		m.templateManifest = msg.manifest
		if err := m.createProjectFromTemplate(); err != nil {
			m.err = err
			m.phase = phaseError
			return m, nil
		}
		m.phase = phaseCreateProject
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

// handleKey dispatches a key press to the handler for the current phase. The
// tour is a linear wizard with a few branches; the high-level flow is:
//
//	welcome
//	  → AI-tools check → [AI step → MCP setup] ─┐
//	                                            ↓
//	  load devices → device list ──→ Other Linux → apt install → enter hostname ─┐
//	       │                                                                     │
//	       └→ pick device → OS installed?                                        │
//	             ├ yes → scan LAN → pick existing device ──────────────→ device found
//	             └ no  → storage guide → drive wait → device name                │
//	                       → wifi detect → wifi question                         │
//	                          (→ scan → network picker) (→ manual SSID)          │
//	                          → wifi password → ready to install                 │
//	                          → run OS install → boot instructions → discovering │
//	                          → device found ←──────────────────────────────────┘
//	  device found → "deploy a sample app?"
//	     ├ yes → template loading → template picker → create project → run project → cloud (done)
//	     └ no  → AI-tools check (loops back into onboarding)
//
// Text-input phases route to handleTextInput; spinner/async phases accept only
// ctrl+c; the terminal phases (cloud/done/error) quit on any key.
func (m tourWizardModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Text input phases route keys to the embedded textinput.
	switch m.phase {
	case phaseDeviceName, phaseWifiPassword, phaseWifiManualSSID, phaseEnterHostname:
		return m.handleTextInput(msg)
	}

	key := msg.String()

	switch m.phase {
	case phaseWelcome:
		return m.handleWelcomeKey(key)
	case phaseDeviceList:
		return m.handleDeviceListKey(key)
	case phaseOSInstalled:
		return m.handleOSInstalledKey(key)
	case phaseExistingDevicePicker:
		return m.handleExistingDevicePickerKey(key)
	case phaseAptInstall:
		return m.handleAptInstallKey(key)
	case phaseStorageGuide:
		return m.handleStorageGuideKey(key)
	case phaseDriveWait:
		return m.handleDriveWaitKey(key)
	case phaseWifiQuestion:
		return m.handleWifiQuestionKey(key)
	case phaseWifiNetworkPicker:
		return m.handleWifiNetworkPickerKey(key)
	case phaseReadyToInstall:
		return m.handleReadyToInstallKey(key)
	case phaseNativeInstall:
		if key == "enter" || key == " " {
			m.phase = phaseInstalling
			return m, m.cmdNativeOSInstall()
		}
		if key == "q" || key == "ctrl+c" {
			return m, tea.Quit
		}
		return m, nil
	case phaseBootInstructions:
		return m.handleBootInstructionsKey(key)
	case phaseDeviceFound:
		return m.handleDeviceFoundKey(key)
	case phaseCreateProjectPrompt:
		return m.handleCreateProjectPromptKey(key)
	case phaseTemplatePicker:
		return m.handleTemplatePickerKey(key)
	case phaseCreateProject:
		return m.handleCreateProjectKey(key)
	case phaseAICheck:
		return m.handleAICheckKey(key)
	case phaseAIMCPSetup:
		return m.handleAIMCPSetupKey(key)
	case phaseCompletions:
		return m.handleCompletionsKey(key)
	case phaseCloud, phaseDone, phaseError:
		return m, tea.Quit
	default:
		// Spinner/async phases (loading, scanning, installing, discovering)
		// accept only ctrl+c to abort.
		if key == "ctrl+c" || key == "q" {
			return m, tea.Quit
		}
	}

	return m, nil
}

// moveMenuCursor adjusts menuCursor for an up/down key within [0, count).
func (m *tourWizardModel) moveMenuCursor(key string, count int) {
	switch key {
	case "up", "k":
		if m.menuCursor > 0 {
			m.menuCursor--
		}
	case "down", "j":
		if m.menuCursor < count-1 {
			m.menuCursor++
		}
	}
}

func (m tourWizardModel) handleWelcomeKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "enter", " ":
		m.phase = phaseLoadDevices
		return m, loadDevicesCmd()
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleDeviceListKey(key string) (tea.Model, tea.Cmd) {
	total := len(m.devices) + 1 // +1 for "Other Linux"
	switch key {
	case "up", "k":
		if m.deviceCursor > 0 {
			m.deviceCursor--
		}
	case "down", "j":
		if m.deviceCursor < total-1 {
			m.deviceCursor++
		}
	case "enter", " ":
		if m.deviceCursor < len(m.devices) {
			dev := m.devices[m.deviceCursor]
			m.selected = &dev
			tourStage(m.ctx, "physical", "target_selected", "completed", nil, "select_target")
			m.useNVMe = deviceUsesNVMe(dev.Key)
			m.phase = phaseOSInstalled
			m.menuCursor = 0
		} else {
			m.selected = nil
			m.phase = phaseAptInstall
		}
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleOSInstalledKey(key string) (tea.Model, tea.Cmd) {
	m.moveMenuCursor(key, 2)
	switch key {
	case "enter", " ":
		if m.menuCursor == 0 {
			// WendyOS already installed — scan the network
			m.phase = phaseExistingDeviceScan
			return m, scanLANDevicesCmd()
		}
		// Need to install
		if tourNeedsNativeInstaller(m.selected) {
			m.phase = phaseNativeInstall
			return m, nil
		}
		m.phase = phaseStorageGuide
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleExistingDevicePickerKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "up", "k":
		if m.lanCursor > 0 {
			m.lanCursor--
		}
	case "down", "j":
		if m.lanCursor < len(m.lanDevices) {
			m.lanCursor++
		}
	case "r":
		// re-scan
		m.phase = phaseExistingDeviceScan
		return m, scanLANDevicesCmd()
	case "enter", " ":
		if m.lanCursor < len(m.lanDevices) {
			dev := m.lanDevices[m.lanCursor]
			m.foundAddr = preferredLANAddress(dev)
			m.foundName = dev.DisplayName
			m.targetName = strings.TrimSuffix(dev.Hostname, ".local")
			m.hostname = m.foundAddr
			m.phase = phaseDiscovering
			m.discoveryStarted = time.Now()
			return m, m.cmdDiscoveryCheck()
		} else {
			// "Enter manually" option at bottom of list
			m.phase = phaseEnterHostname
			m.input.Placeholder = "e.g. my-pi or 192.168.1.100"
			m.input.SetValue("")
			m.input.Focus()
		}
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleAptInstallKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "enter", " ":
		m.phase = phaseEnterHostname
		m.input.Placeholder = "e.g. 192.168.1.50 or my-device"
		m.input.SetValue("")
		m.input.Focus()
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleStorageGuideKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "enter", " ":
		drives, err := listExternalDrives()
		if err != nil {
			m.err = err
			m.phase = phaseError
			return m, nil
		}
		m.phase = phaseDriveWait
		m.drives = drives
		m.driveCursor = 0
		return m, rescanDrivesAfter(2 * time.Second)
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleDriveWaitKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "up", "k":
		if m.driveCursor > 0 {
			m.driveCursor--
		}
	case "down", "j":
		if m.driveCursor < len(m.drives)-1 {
			m.driveCursor++
		}
	case "enter", " ":
		if len(m.drives) > 0 && m.driveCursor < len(m.drives) {
			d := m.drives[m.driveCursor]
			m.selDrive = &d
			m.phase = phaseDeviceName
			m.input.Placeholder = "e.g. my-pi (lowercase, hyphens ok)"
			m.input.SetValue("")
			m.input.Focus()
		}
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleWifiQuestionKey(key string) (tea.Model, tea.Cmd) {
	opts := wifiQuestionOptions(m.detectedSSID)
	m.moveMenuCursor(key, len(opts))
	switch key {
	case "enter", " ":
		switch m.menuCursor {
		case 0:
			if m.detectedSSID != "" {
				// "Yes, use [detectedSSID]"
				m.wifiSSID = m.detectedSSID
				if m.detectedPass != "" {
					m.wifiPass = m.detectedPass
					m.phase = phaseReadyToInstall
				} else {
					m.phase = phaseWifiPassword
					m.input.Placeholder = "WiFi password (leave empty for open network)"
					m.input.EchoMode = textinput.EchoPassword
					m.input.SetValue("")
					m.input.Focus()
				}
			} else {
				// "Scan for nearby networks"
				m.phase = phaseWifiScanLoading
				return m, scanWifiCmd()
			}
		case 1:
			if m.detectedSSID != "" {
				// "Scan for a different network"
				m.phase = phaseWifiScanLoading
				return m, scanWifiCmd()
			} else {
				// "Enter WiFi credentials manually"
				m.phase = phaseWifiManualSSID
				m.input.Placeholder = "WiFi network name (SSID)"
				m.input.EchoMode = textinput.EchoNormal
				m.input.SetValue("")
				m.input.Focus()
			}
		case 2:
			if m.detectedSSID != "" {
				// "Enter WiFi credentials manually"
				m.phase = phaseWifiManualSSID
				m.input.Placeholder = "WiFi network name (SSID)"
				m.input.EchoMode = textinput.EchoNormal
				m.input.SetValue("")
				m.input.Focus()
			} else {
				// "Skip WiFi setup"
				m.wifiSSID = ""
				m.wifiPass = ""
				m.phase = phaseReadyToInstall
			}
		case 3:
			// "Skip WiFi setup" (only when detectedSSID != "")
			m.wifiSSID = ""
			m.wifiPass = ""
			m.phase = phaseReadyToInstall
		}
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleWifiNetworkPickerKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "up", "k":
		if m.scanCursor > 0 {
			m.scanCursor--
		}
	case "down", "j":
		if m.scanCursor < len(m.scanNetworks)-1 {
			m.scanCursor++
		}
	case "enter", " ":
		if len(m.scanNetworks) > 0 && m.scanCursor < len(m.scanNetworks) {
			net := m.scanNetworks[m.scanCursor]
			m.wifiSSID = net.SSID
			if supportsKeychainLookup {
				if pwd, err := lookupKeychainPassword(net.SSID); err == nil && pwd != "" {
					m.wifiPass = pwd
					m.phase = phaseReadyToInstall
					return m, nil
				}
			}
			m.phase = phaseWifiPassword
			m.input.Placeholder = "WiFi password (leave empty for open network)"
			m.input.EchoMode = textinput.EchoPassword
			m.input.SetValue("")
			m.input.Focus()
		}
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleReadyToInstallKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "enter", " ":
		m.phase = phaseInstalling
		return m, m.cmdRunOSInstall()
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleBootInstructionsKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "enter", " ":
		m.phase = phaseDiscovering
		m.discoveryStarted = time.Time{}
		return m, m.cmdHardwareDiscoveryStart()
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleDeviceFoundKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "enter", " ":
		m.phase = phaseCreateProjectPrompt
		m.menuCursor = 0
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleCreateProjectPromptKey(key string) (tea.Model, tea.Cmd) {
	m.moveMenuCursor(key, 2)
	switch key {
	case "enter", " ":
		if m.menuCursor == 0 {
			m.phase = phaseTemplateLoading
			return m, func() tea.Msg {
				err := m.createPythonProject()
				return tourSampleCreatedMsg{path: m.projectPath, id: m.projectID, err: err}
			}
		}
		// Skip deploying a sample app — finish the tour. AI-tooling setup was
		// already offered at the start, so there's nothing left to do here.
		m.phase = phaseCloud
		return m, nil
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleTemplatePickerKey(key string) (tea.Model, tea.Cmd) {
	total := len(m.templateItems) + 1 // +1 for built-in
	switch key {
	case "up", "k":
		if m.templateCursor > 0 {
			m.templateCursor--
		}
	case "down", "j":
		if m.templateCursor < total-1 {
			m.templateCursor++
		}
	case "enter", " ":
		if m.templateCursor < len(m.templateItems) {
			m.selectedTemplate = m.templateItems[m.templateCursor].Name
			m.phase = phaseTemplateDownloading
			return m, m.downloadTourTemplateCmd()
		}
		// Built-in Python template
		if err := m.createPythonProject(); err != nil {
			m.err = err
			m.phase = phaseError
			return m, nil
		}
		m.phase = phaseCreateProject
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleCreateProjectKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "enter", " ":
		m.phase = phaseRunProject
		return m, m.cmdRunProject()
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleAICheckKey(key string) (tea.Model, tea.Cmd) {
	m.moveMenuCursor(key, 2)
	switch key {
	case "enter", " ":
		if (m.claudePath != "" || m.codexPath != "") && m.menuCursor == 0 {
			return m, runMCPSetupCmd()
		}
		return m.advanceToDeviceSetup()
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

func (m tourWizardModel) handleAIMCPSetupKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "enter", " ":
		return m.advanceToDeviceSetup()
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

// advanceToDeviceSetup leaves the AI-tooling onboarding. When shell completions
// aren't installed yet, it first offers to install them; otherwise it begins
// device discovery directly.
func (m tourWizardModel) advanceToDeviceSetup() (tea.Model, tea.Cmd) {
	if !tourCompletionsInstalled() {
		m.phase = phaseCompletions
		m.menuCursor = 0
		return m, nil
	}
	m.phase = phaseLoadDevices
	return m, loadDevicesCmd()
}

// tourCompletionsInstalled reports whether shell completions have already been
// installed through the CLI.
func tourCompletionsInstalled() bool {
	cfg, err := config.Load()
	return err == nil && cfg.CompletionInstalled
}

func (m tourWizardModel) handleCompletionsKey(key string) (tea.Model, tea.Cmd) {
	m.moveMenuCursor(key, 2)
	switch key {
	case "enter", " ":
		if m.menuCursor == 0 {
			return m, m.cmdInstallCompletions()
		}
		// Skip — proceed to device discovery.
		m.phase = phaseLoadDevices
		return m, loadDevicesCmd()
	case "q", "ctrl+c":
		return m, tea.Quit
	}
	return m, nil
}

// cmdInstallCompletions installs shell completions in-process, off the render
// loop, so the alt-screen tour never flashes out to a subprocess. Install
// output is discarded; the result is surfaced via the tour's own UI.
func (m tourWizardModel) cmdInstallCompletions() tea.Cmd {
	root := m.root
	return func() tea.Msg {
		if root == nil {
			return tourCompletionInstallDoneMsg{}
		}
		err := installCompletionsForCurrentShell(root, io.Discard)
		return tourCompletionInstallDoneMsg{err: err}
	}
}

// handleTextInput routes key events to the embedded textinput and advances the
// phase when Enter is pressed with a valid value.
func (m tourWizardModel) handleTextInput(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		return m, tea.Quit
	case "enter":
		val := strings.TrimSpace(m.input.Value())
		switch m.phase {
		case phaseDeviceName:
			if err := validateDeviceNameTour(val); err == nil {
				m.inputErr = nil
				m.deviceName = val
				m.targetName = val
				m.phase = phaseWifiDetect
				return m, detectWifiCmd()
			} else {
				m.inputErr = err
			}
		case phaseEnterHostname:
			if val != "" {
				m.hostname = val
				m.targetName = val
				if m.selected != nil {
					// "already installed" path: skip OS install, go discover
					m.phase = phaseBootInstructions
				} else {
					// apt path: instructions already shown
					m.phase = phaseBootInstructions
				}
			}
		case phaseWifiPassword:
			m.wifiPass = val
			m.phase = phaseReadyToInstall
		case phaseWifiManualSSID:
			if val != "" {
				m.wifiSSID = val
				m.phase = phaseWifiPassword
				m.input.Placeholder = "WiFi password (leave empty for open network)"
				m.input.EchoMode = textinput.EchoPassword
				m.input.SetValue("")
				m.input.Focus()
				var cmd tea.Cmd
				m.input, cmd = m.input.Update(msg)
				return m, cmd
			}
		}
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// ─── View ─────────────────────────────────────────────────────────────────────

func (m tourWizardModel) View() string {
	w := m.width
	if w == 0 {
		w = 82
	}
	inner := w - 10
	if inner < 40 {
		if tourHasCommandOutput(m.phase) {
			inner = max(8, inner)
		} else {
			inner = 40
		}
	}

	var body string
	switch m.phase {
	case phaseWelcome:
		body = m.viewWelcome(inner)
	case phaseLoadDevices:
		body = m.viewLoading(inner)
	case phaseDeviceList:
		body = m.viewDeviceList(inner)
	case phaseOSInstalled:
		body = m.viewOSInstalled(inner)
	case phaseExistingDeviceScan:
		body = m.viewExistingDeviceScan(inner)
	case phaseExistingDevicePicker:
		body = m.viewExistingDevicePicker(inner)
	case phaseEnterHostname:
		body = m.viewEnterHostname(inner)
	case phaseAptInstall:
		body = m.viewAptInstall(inner)
	case phaseStorageGuide:
		body = m.viewStorageGuide(inner)
	case phaseDriveWait:
		body = m.viewDriveWait(inner)
	case phaseDeviceName:
		body = m.viewDeviceName(inner)
	case phaseWifiDetect:
		body = m.viewWifiDetect(inner)
	case phaseWifiQuestion:
		body = m.viewWifiQuestion(inner)
	case phaseWifiScanLoading:
		body = m.viewWifiScanLoading(inner)
	case phaseWifiNetworkPicker:
		body = m.viewWifiNetworkPicker(inner)
	case phaseWifiPassword, phaseWifiManualSSID:
		body = m.viewTextInput(inner)
	case phaseReadyToInstall:
		body = m.viewReadyToInstall(inner)
	case phaseInstalling:
		body = wizSubStyle.Render("Installing WendyOS...")
	case phaseBootInstructions:
		body = m.viewBootInstructions(inner)
	case phaseDiscovering:
		body = m.viewDiscovering(inner)
	case phaseDeviceFound:
		body = m.viewDeviceFound(inner)
	case phaseCreateProjectPrompt:
		body = m.viewCreateProjectPrompt(inner)
	case phaseTemplateLoading:
		body = wizSubStyle.Render("Fetching available templates…")
	case phaseTemplatePicker:
		body = m.viewTemplatePicker(inner)
	case phaseTemplateDownloading:
		body = wizSubStyle.Render(fmt.Sprintf("Downloading template %q…", m.selectedTemplate))
	case phaseCreateProject:
		body = m.viewCreateProject(inner)
	case phaseRunProject:
		body = wizSubStyle.Render("Running your project on the device…")
	case phaseAICheck:
		body = m.viewAICheck(inner)
	case phaseAIMCPSetup:
		body = m.viewAIMCPSetup(inner)
	case phaseCompletions:
		body = m.viewCompletions(inner)
	case phaseCloud:
		body = m.viewCloud(inner)
	case phaseError:
		body = m.viewError(inner)
	case phaseNativeInstall:
		body = wizTitleStyle.Render("Install your Jetson developer kit") + "\n\n" + wizBodyStyle.Width(inner).Render("Use the developer kit's USB data/recovery port and power supply. The installer will explain recovery mode, ask for storage, and confirm what will be erased. Custom robot carriers should keep their vendor OS and use the Agent installation path instead.\n\nAfter installation, power on the device and select it from the discovery list. No external drive adapter is required for full recovery.") + "\n\n" + wizHintStyle.Render("Enter to open the board-specific installer · q to exit")
	case phaseSampleReadiness:
		body = wizSubStyle.Render("Waiting for the sample's HTTP response (up to 45 seconds)…")
	case phaseDone:
		return ""
	default:
		body = ""
	}

	return wizBorderStyle.Width(inner).Render(body) + "\n" + m.viewCommands()
}

// viewCommands deliberately bypasses the box's styling and width so commands
// remain complete plain logical lines even on a narrow terminal.
func (m tourWizardModel) viewCommands() string {
	switch m.phase {
	case phaseWelcome:
		return "\nRestart the tour:\nwendy tour\n"
	case phaseAptInstall:
		return "\nRun on your Linux device:\n" + linuxDesktopCommand("", "", linuxDesktopMachineLabel) +
			"\n\nOr install using APT, in this order:\n" +
			"curl -fsSL https://install.wendy.dev/apt-key.gpg | sudo apt-key add -\n" +
			`echo "deb https://apt.wendy.dev stable main" | sudo tee /etc/apt/sources.list.d/wendy.list` + "\n" +
			"sudo apt update && sudo apt install -y wendy-agent\n"
	case phaseCloud:
		var commands string
		if m.projectPath != "" {
			commands = "\nDeploy your sample again:\n" + tourSampleRedeployCommand(runtime.GOOS, m.projectPath, m.foundAddr) + "\n"
		}
		return commands + "\nSign in to Wendy Cloud:\nwendy auth login\n"
	case phaseError:
		var below strings.Builder
		if m.err != nil {
			below.WriteString("\nDiagnostics:\n" + messageWithoutNextSteps(m.err) + "\n")
			if steps := NextSteps(m.err); len(steps) != 0 {
				below.WriteString("\nSuggested commands (replace any address placeholder):\n" + strings.Join(steps, "\n") + "\n")
			}
		}
		below.WriteString("\nRestart the tour:\nwendy tour --hardware\n")
		below.WriteString("\nRetry a failed sample from its project directory:\nwendy run\n")
		return below.String()
	default:
		return ""
	}
}

// ─── individual phase views ───────────────────────────────────────────────────

func (m tourWizardModel) viewWelcome(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Welcome to Wendy") + "\n")
	sb.WriteString(wizSubStyle.Render("Set up a physical device. Downloads and first boot can take several minutes.") + "\n\n")
	sb.WriteString(wizBodyStyle.Width(w).Render(
		"This wizard will:\n"+
			"  1. Flash WendyOS onto your device\n"+
			"  2. Boot it and verify the connection\n"+
			"  3. Deploy and open a working sample app\n\n"+
			"If anything goes wrong you can restart at any time with the command below the box.\n") + "\n")
	sb.WriteString(wizHintStyle.Render("Press Enter to begin"))
	return sb.String()
}

func (m tourWizardModel) viewLoading(w int) string {
	return wizSubStyle.Render("Fetching supported devices…")
}

func (m tourWizardModel) viewDeviceList(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 1 — Select your device") + "\n")
	sb.WriteString(wizSubStyle.Render("Choose the device you want to set up.") + "\n\n")

	total := len(m.devices) + 1
	for i, dev := range m.devices {
		label := dev.Name
		if dev.LatestVersion != "" {
			label += fmt.Sprintf("  (%s)", dev.LatestVersion)
		}
		if i == m.deviceCursor {
			sb.WriteString(wizSelectedStyle.Render("▶ "+label) + "\n")
		} else {
			sb.WriteString(wizNormalStyle.Render("  "+label) + "\n")
		}
	}
	otherLabel := "Other Linux device (apt install)"
	if m.deviceCursor == total-1 {
		sb.WriteString(wizSelectedStyle.Render("▶ "+otherLabel) + "\n")
	} else {
		sb.WriteString(wizNormalStyle.Render("  "+otherLabel) + "\n")
	}

	sb.WriteString("\n" + wizHintStyle.Render("↑/↓ navigate  ·  Enter select  ·  q quit"))
	return sb.String()
}

func (m tourWizardModel) viewOSInstalled(w int) string {
	var sb strings.Builder
	name := ""
	if m.selected != nil {
		name = m.selected.Name
	}
	sb.WriteString(wizTitleStyle.Render("Step 2 — Check existing OS") + "\n")
	sb.WriteString(wizSubStyle.Render("Is WendyOS already installed on your "+name+"?") + "\n\n")

	opts := []string{"Yes, WendyOS is already installed", "No, I need to install it"}
	for i, opt := range opts {
		if i == m.menuCursor {
			sb.WriteString(wizSelectedStyle.Render("▶ "+opt) + "\n")
		} else {
			sb.WriteString(wizNormalStyle.Render("  "+opt) + "\n")
		}
	}
	sb.WriteString("\n" + wizHintStyle.Render("↑/↓ navigate  ·  Enter select"))
	return sb.String()
}

func (m tourWizardModel) viewExistingDeviceScan(w int) string {
	return wizSubStyle.Render("Scanning the network for WendyOS devices…")
}

func (m tourWizardModel) viewExistingDevicePicker(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 2 — Select your device") + "\n")
	sb.WriteString(wizSubStyle.Render("Choose the device that already has WendyOS installed.") + "\n\n")

	if len(m.lanDevices) == 0 {
		sb.WriteString(wizNoticeStyle.Render("No WendyOS devices found on the network.") + "\n\n")
		sb.WriteString(wizBodyStyle.Width(w).Render(
			"Make sure your device is powered on and connected to the same network.") + "\n\n")
	} else {
		for i, dev := range m.lanDevices {
			label := dev.DisplayName
			if dev.AgentVersion != "" {
				label += fmt.Sprintf("  v%s", dev.AgentVersion)
			}
			addr := preferredLANAddress(dev)
			if addr != "" {
				label += fmt.Sprintf("  (%s)", addr)
			}
			if i == m.lanCursor {
				sb.WriteString(wizSelectedStyle.Render("▶ "+label) + "\n")
			} else {
				sb.WriteString(wizNormalStyle.Render("  "+label) + "\n")
			}
		}
		sb.WriteString("\n")
	}

	// "Enter manually" option always at the bottom
	manualLabel := "Enter hostname / IP manually"
	if m.lanCursor == len(m.lanDevices) {
		sb.WriteString(wizSelectedStyle.Render("▶ "+manualLabel) + "\n")
	} else {
		sb.WriteString(wizNormalStyle.Render("  "+manualLabel) + "\n")
	}

	sb.WriteString("\n" + wizHintStyle.Render("↑/↓ navigate  ·  Enter select  ·  r rescan  ·  q quit"))
	return sb.String()
}

func (m tourWizardModel) viewEnterHostname(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 2 — Find your device") + "\n")
	var hint string
	if m.selected != nil {
		hint = "Enter the hostname or IP of your existing " + m.selected.Name + "."
	} else {
		hint = "Enter the hostname or IP address of your device."
	}
	sb.WriteString(wizSubStyle.Render(hint) + "\n\n")
	sb.WriteString(m.input.View() + "\n\n")
	sb.WriteString(wizHintStyle.Render("Enter to confirm"))
	return sb.String()
}

func (m tourWizardModel) viewAptInstall(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 2 — Install the Wendy Agent") + "\n")
	sb.WriteString(wizSubStyle.Width(w).Render("Run the installer command below the box on your Linux device, or use the APT commands below in order.") + "\n\n")
	sb.WriteString(wizBodyStyle.Width(w).Render("Once the agent is installed and the service is running, press Enter.") + "\n\n")
	sb.WriteString(wizHintStyle.Render("Enter to continue"))
	return sb.String()
}

func (m tourWizardModel) viewStorageGuide(w int) string {
	var sb strings.Builder
	name := ""
	if m.selected != nil {
		name = m.selected.Name
	}
	sb.WriteString(wizTitleStyle.Render("Step 2 — Prepare storage") + "\n")
	if m.useNVMe {
		sb.WriteString(wizSubStyle.Render("Your "+name+" uses an NVMe SSD.") + "\n\n")
		sb.WriteString(wizBodyStyle.Width(w).Render(
			"You'll need:\n"+
				"  • An M.2 NVMe SSD (any capacity)\n"+
				"  • A USB-C or NVMe-to-USB adapter\n\n"+
				"Insert the SSD into the adapter and plug it into this computer.\n"+
				"The next screen will detect it automatically.") + "\n")
	} else {
		sb.WriteString(wizSubStyle.Render("Your "+name+" uses a microSD card.") + "\n\n")
		sb.WriteString(wizBodyStyle.Width(w).Render(
			"You'll need:\n"+
				"  • A microSD card (8 GB minimum, Class 10 or better)\n"+
				"  • An SD card reader connected to this computer\n\n"+
				"Insert the SD card and plug in the reader now.\n"+
				"The next screen will detect it automatically.") + "\n")
	}
	sb.WriteString("\n" + wizHintStyle.Render("Enter when ready"))
	return sb.String()
}

func (m tourWizardModel) viewDriveWait(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 3 — Select target drive") + "\n")
	sb.WriteString(wizSubStyle.Render("Select the drive to install WendyOS onto. Refreshes every 2 s.") + "\n\n")

	if len(m.drives) == 0 {
		sb.WriteString(wizNoticeStyle.Render("No external drives detected — insert your drive now.") + "\n")
	} else {
		for i, d := range m.drives {
			label := fmt.Sprintf("%-28s  %s  %s", d.Name, d.DevicePath, d.Size)
			if i == m.driveCursor {
				sb.WriteString(wizSelectedStyle.Render("▶ "+label) + "\n")
			} else {
				sb.WriteString(wizNormalStyle.Render("  "+label) + "\n")
			}
		}
	}

	sb.WriteString("\n" + wizHintStyle.Render("↑/↓ navigate  ·  Enter select  ·  auto-refreshing"))
	return sb.String()
}

func (m tourWizardModel) viewDeviceName(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 4 — Name your device") + "\n")
	sb.WriteString(wizSubStyle.Render("Give your device a short, memorable hostname.") + "\n\n")
	sb.WriteString(m.input.View() + "\n\n")
	if m.inputErr != nil {
		sb.WriteString(wizErrorStyle.Render("✗ "+m.inputErr.Error()) + "\n\n")
	} else {
		sb.WriteString(wizBodyStyle.Width(w).Render("Lowercase letters, digits, and hyphens only. Min 3 characters.") + "\n\n")
	}
	sb.WriteString(wizHintStyle.Render("Enter to confirm"))
	return sb.String()
}

func (m tourWizardModel) viewWifiDetect(w int) string {
	return wizSubStyle.Render("Detecting WiFi network…")
}

func wifiQuestionOptions(detected string) []string {
	if detected != "" {
		return []string{
			fmt.Sprintf("Yes, use \"%s\"", detected),
			"Scan for a different network",
			"Enter WiFi credentials manually",
			"Skip WiFi setup",
		}
	}
	return []string{
		"Scan for nearby networks",
		"Enter WiFi credentials manually",
		"Skip WiFi setup",
	}
}

func (m tourWizardModel) viewWifiQuestion(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 5 — WiFi setup") + "\n")
	if m.detectedSSID != "" {
		sb.WriteString(wizSubStyle.Render(fmt.Sprintf("This computer is connected to \"%s\".", m.detectedSSID)) + "\n")
		sb.WriteString(wizBodyStyle.Width(w).Render("Pre-configure the device with the same network?") + "\n\n")
	} else {
		sb.WriteString(wizBodyStyle.Width(w).Render("Pre-configure WiFi so your device connects on first boot.") + "\n\n")
	}

	opts := wifiQuestionOptions(m.detectedSSID)
	for i, opt := range opts {
		if i == m.menuCursor {
			sb.WriteString(wizSelectedStyle.Render("▶ "+opt) + "\n")
		} else {
			sb.WriteString(wizNormalStyle.Render("  "+opt) + "\n")
		}
	}
	sb.WriteString("\n" + wizHintStyle.Render("↑/↓ navigate  ·  Enter select"))
	return sb.String()
}

func (m tourWizardModel) viewWifiScanLoading(w int) string {
	return wizSubStyle.Render("Scanning for nearby WiFi networks…")
}

func (m tourWizardModel) viewWifiNetworkPicker(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 5 — Select WiFi network") + "\n")
	sb.WriteString(wizSubStyle.Render("Choose the network to provision on your device.") + "\n\n")

	if len(m.scanNetworks) == 0 {
		sb.WriteString(wizNoticeStyle.Render("No networks found nearby.") + "\n\n")
		sb.WriteString(wizHintStyle.Render("Press q to quit"))
	} else {
		for i, net := range m.scanNetworks {
			label := net.SSID
			if net.SignalStrength > 0 {
				label += fmt.Sprintf("  (%d%%)", net.SignalStrength)
			}
			if i == m.scanCursor {
				sb.WriteString(wizSelectedStyle.Render("▶ "+label) + "\n")
			} else {
				sb.WriteString(wizNormalStyle.Render("  "+label) + "\n")
			}
		}
		sb.WriteString("\n" + wizHintStyle.Render("↑/↓ navigate  ·  Enter select  ·  q quit"))
	}
	return sb.String()
}

func (m tourWizardModel) viewTextInput(w int) string {
	var sb strings.Builder
	var title, hint string
	switch m.phase {
	case phaseWifiPassword:
		title = "WiFi Password"
		hint = fmt.Sprintf("Password for \"%s\" (leave blank for open network)", m.wifiSSID)
	case phaseWifiManualSSID:
		title = "WiFi Network"
		hint = "Enter the name (SSID) of the network"
	}
	sb.WriteString(wizTitleStyle.Render(title) + "\n")
	sb.WriteString(wizSubStyle.Render(hint) + "\n\n")
	sb.WriteString(m.input.View() + "\n\n")
	sb.WriteString(wizHintStyle.Render("Enter to confirm"))
	return sb.String()
}

func (m tourWizardModel) viewReadyToInstall(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Ready to install WendyOS") + "\n\n")

	deviceName := ""
	if m.selected != nil {
		deviceName = m.selected.Name
	}
	drive := ""
	if m.selDrive != nil {
		drive = fmt.Sprintf("%s (%s, %s)", m.selDrive.Name, m.selDrive.DevicePath, m.selDrive.Size)
	}

	sb.WriteString(fmt.Sprintf("  Device type:  %s\n", deviceName))
	sb.WriteString(fmt.Sprintf("  Hostname:     %s\n", m.deviceName))
	sb.WriteString(fmt.Sprintf("  Drive:        %s\n", drive))
	if m.wifiSSID != "" {
		sb.WriteString(fmt.Sprintf("  WiFi SSID:    %s\n", m.wifiSSID))
	} else {
		sb.WriteString("  WiFi:         (skipped)\n")
	}

	sb.WriteString("\n")
	sb.WriteString(wizNoticeStyle.Render("All data on the drive will be erased.") + "\n\n")
	sb.WriteString(wizHintStyle.Render("Enter to begin install  ·  q to quit"))
	return sb.String()
}

func (m tourWizardModel) viewBootInstructions(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 6 — Boot your device") + "\n\n")

	if m.selected != nil {
		name := m.selected.Name
		if m.useNVMe {
			sb.WriteString(wizBodyStyle.Width(w).Render(
				"1. Eject the drive from this computer.\n"+
					"2. Insert the NVMe into your "+name+".\n"+
					"3. Connect the "+name+" to this computer via USB-C.\n"+
					"   (USB connection recommended — WiFi is optional.)\n"+
					"4. Power on the "+name+".") + "\n")
		} else {
			sb.WriteString(wizBodyStyle.Width(w).Render(
				"1. Eject the SD card from this computer.\n"+
					"2. Insert the SD card into your "+name+".\n"+
					"3. Connect the "+name+" to this computer via USB or Ethernet.\n"+
					"   (Wired connection recommended — WiFi is optional.)\n"+
					"4. Power on the "+name+".") + "\n")
		}
	} else {
		sb.WriteString(wizBodyStyle.Width(w).Render(
			"1. Make sure the Wendy agent is running on your device.\n"+
				"2. Connect the device to the same network as this computer.\n"+
				"   USB connection is recommended if available.") + "\n")
	}

	sb.WriteString("\n")
	if m.targetName != "" {
		sb.WriteString(wizBodyStyle.Width(w).Render(
			fmt.Sprintf("Once powered on, Wendy will scan for \"%s\" on the network.", m.targetName)) + "\n")
	}

	sb.WriteString("\n" + wizHintStyle.Render("Enter when powered on and connected"))
	return sb.String()
}

func (m tourWizardModel) viewDiscovering(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 7 — Waiting for device") + "\n\n")

	target := m.targetName
	if target == "" {
		target = m.hostname
	}
	sb.WriteString(wizSubStyle.Render(fmt.Sprintf("Scanning for \"%s\" on the network…", target)) + "\n\n")
	sb.WriteString(wizBodyStyle.Width(w).Render(
		"This can take 30–90 seconds while the device boots.\n"+
			"Make sure it is powered on and connected via USB or the same WiFi network.") + "\n\n")
	sb.WriteString(wizHintStyle.Render("q to quit"))
	return sb.String()
}

func (m tourWizardModel) viewDeviceFound(w int) string {
	var sb strings.Builder
	sb.WriteString(wizSuccessStyle.Render("Device is online!") + "\n\n")
	sb.WriteString(wizBodyStyle.Width(w).Render(
		fmt.Sprintf("Found \"%s\" at %s", m.foundName, m.foundAddr)) + "\n\n")
	sb.WriteString(wizBodyStyle.Width(w).Render("Let's deploy your first Python app.") + "\n\n")
	sb.WriteString(wizHintStyle.Render("Enter to continue"))
	return sb.String()
}

func (m tourWizardModel) viewCreateProjectPrompt(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 8 — Sample app") + "\n")
	sb.WriteString(wizBodyStyle.Width(w).Render("Would you like to deploy a sample app to your device?") + "\n\n")

	opts := []string{"Yes, create a sample app", "No, skip"}
	for i, opt := range opts {
		if i == m.menuCursor {
			sb.WriteString(wizSelectedStyle.Render("▶ "+opt) + "\n")
		} else {
			sb.WriteString(wizNormalStyle.Render("  "+opt) + "\n")
		}
	}
	sb.WriteString("\n" + wizHintStyle.Render("↑/↓ navigate  ·  Enter select  ·  q quit"))
	return sb.String()
}

func (m tourWizardModel) viewTemplatePicker(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 8 — Choose a template") + "\n")
	sb.WriteString(wizSubStyle.Render("Select a starting point for your app.") + "\n\n")

	total := len(m.templateItems) + 1
	for i, t := range m.templateItems {
		label := t.Name
		if t.Description != "" {
			label += "  — " + t.Description
		}
		if i == m.templateCursor {
			sb.WriteString(wizSelectedStyle.Render("▶ "+label) + "\n")
		} else {
			sb.WriteString(wizNormalStyle.Render("  "+label) + "\n")
		}
	}
	builtinLabel := "Hello World  — built-in Python HTTP server"
	if m.templateCursor == total-1 {
		sb.WriteString(wizSelectedStyle.Render("▶ "+builtinLabel) + "\n")
	} else {
		sb.WriteString(wizNormalStyle.Render("  "+builtinLabel) + "\n")
	}

	sb.WriteString("\n" + wizHintStyle.Render("↑/↓ navigate  ·  Enter select  ·  q quit"))
	return sb.String()
}

func (m tourWizardModel) viewCreateProject(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Step 8 — Sample Python project") + "\n\n")

	if m.projectPath != "" {
		sb.WriteString(wizSuccessStyle.Render("Project created at:") + "\n")
		sb.WriteString("  " + wizCodeStyle.Render(m.projectPath) + "\n\n")
		sb.WriteString(wizBodyStyle.Width(w).Render("It's a simple HTTP server. Once deployed, visit:") + "\n")
		deviceHost := strings.TrimSpace(m.foundAddr)
		if h, _, err := net.SplitHostPort(deviceHost); err == nil {
			deviceHost = h
		}
		if deviceHost == "" {
			deviceHost = strings.TrimSpace(m.hostname)
		}
		if deviceHost == "" {
			target := strings.TrimSpace(m.targetName)
			if net.ParseIP(target) != nil {
				deviceHost = target
			} else {
				deviceHost = target + ".local"
			}
		}
		sb.WriteString("  " + wizCodeStyle.Render(fmt.Sprintf("http://%s:8000", deviceHost)) + "\n\n")
		sb.WriteString(wizBodyStyle.Width(w).Render("Press Enter to build and deploy it now.") + "\n\n")
		sb.WriteString(wizHintStyle.Render("Enter to deploy  ·  q to quit"))
	} else {
		sb.WriteString(wizSubStyle.Render("Creating project…") + "\n")
	}
	return sb.String()
}

func (m tourWizardModel) viewAICheck(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Connect your AI coding assistant") + "\n\n")

	var detected []string
	if m.claudePath != "" {
		detected = append(detected, "Claude Code")
	}
	if m.codexPath != "" {
		detected = append(detected, "Codex")
	}
	sb.WriteString(wizSuccessStyle.Render("Detected: "+strings.Join(detected, ", ")) + "\n\n")
	sb.WriteString(wizBodyStyle.Width(w).Render(
		"Set up the Wendy MCP server so your assistant can talk to your devices "+
			"directly — list devices, manage containers, read telemetry, and more?") + "\n\n")

	opts := []string{"Yes, set up MCP now", "No, skip"}
	for i, opt := range opts {
		if i == m.menuCursor {
			sb.WriteString(wizSelectedStyle.Render("▶ "+opt) + "\n")
		} else {
			sb.WriteString(wizNormalStyle.Render("  "+opt) + "\n")
		}
	}
	sb.WriteString("\n" + wizHintStyle.Render("↑/↓ navigate  ·  Enter select"))
	return sb.String()
}

func (m tourWizardModel) viewAIMCPSetup(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("MCP Setup") + "\n\n")
	if len(m.mcpSetupResult) == 0 {
		sb.WriteString(wizSubStyle.Render("Configuring…") + "\n")
	} else {
		restart := false
		for _, r := range m.mcpSetupResult {
			switch {
			case r.err != nil:
				sb.WriteString(wizErrorStyle.Render(fmt.Sprintf("✗ %s: %v", r.tool, r.err)) + "\n")
			case r.note != "":
				sb.WriteString(wizSuccessStyle.Render(mcpSetupResultLine(r)) + "\n")
			default:
				restart = true
				sb.WriteString(wizSuccessStyle.Render(fmt.Sprintf("✓ %s configured", r.tool)) + "\n")
			}
		}
		sb.WriteString("\n")
		if restart {
			sb.WriteString(wizBodyStyle.Width(w).Render(
				"Restart your AI assistant to activate the Wendy MCP server.\n"+
					"It will then have tools to list devices, manage containers,\n"+
					"read telemetry, and more.") + "\n\n")
		}
		sb.WriteString(wizHintStyle.Render("Enter to continue"))
	}
	return sb.String()
}

func (m tourWizardModel) viewCompletions(w int) string {
	var sb strings.Builder
	sb.WriteString(wizTitleStyle.Render("Enable shell completions") + "\n\n")
	sb.WriteString(wizBodyStyle.Width(w).Render(
		"Install tab completions for the `wendy` command so your shell can "+
			"complete subcommands, flags, and device names?") + "\n\n")

	opts := []string{"Yes, install completions", "No, skip"}
	for i, opt := range opts {
		if i == m.menuCursor {
			sb.WriteString(wizSelectedStyle.Render("▶ "+opt) + "\n")
		} else {
			sb.WriteString(wizNormalStyle.Render("  "+opt) + "\n")
		}
	}
	sb.WriteString("\n" + wizHintStyle.Render("↑/↓ navigate  ·  Enter select"))
	return sb.String()
}

func (m tourWizardModel) viewCloud(w int) string {
	var sb strings.Builder
	sb.WriteString(wizSuccessStyle.Render("You're all set!") + "\n\n")
	intro := "Your device is running, your first app is deployed."
	if m.projectPath == "" {
		// Reached by skipping the sample-app deployment.
		intro = "Your device is up and running."
	}
	if m.projectPath != "" {
		sb.WriteString(wizBodyStyle.Width(w).Render("Your sample answered successfully at "+m.sampleURL()+".\n\nEdit app.py in "+m.projectPath+" and deploy again with the command below the box.\n\n") + "\n")
	}
	sb.WriteString(wizBodyStyle.Width(w).Render(
		intro+"\n\n"+
			"When you're ready to manage multiple devices remotely,\n"+
			"Wendy Cloud can help. Sign in with the command below the box:") + "\n\n")
	sb.WriteString(wizBodyStyle.Width(w).Render(
		"Wendy Cloud provides:\n"+
			"  • Remote access to all your devices\n"+
			"  • Certificate-based mTLS authentication\n"+
			"  • App deployment pipelines\n\n"+
			"Docs: https://docs.wendy.dev/latest") + "\n\n")
	sb.WriteString(wizHintStyle.Render("Press any key to exit"))
	return sb.String()
}

func tourSampleRedeployCommand(goos, projectPath, address string) string {
	quote := agentdial.ShellQuoteArg
	if goos == "windows" {
		quote = powershellSingleQuote
	}
	return "wendy run --prefix " + quote(projectPath) + " --device " + quote(address) + " --detach"
}

func (m tourWizardModel) viewError(w int) string {
	var sb strings.Builder
	sb.WriteString(wizErrorStyle.Render("Something went wrong") + "\n\n")
	if m.err != nil {
		sb.WriteString(wizBodyStyle.Width(w).Render("See the diagnostics and suggested commands below the box.") + "\n\n")
	}
	sb.WriteString(wizBodyStyle.Width(w).Render("You can restart the tour at any time with the command below the box.") + "\n\n")
	sb.WriteString(wizBodyStyle.Width(w).Render("If the image was already written, choose the already-installed option. For a failed sample, use the retry command below from the project directory shown earlier.") + "\n\n")
	sb.WriteString(wizHintStyle.Render("Press any key to exit"))
	return sb.String()
}

// ─── tea.Cmd helpers ──────────────────────────────────────────────────────────

func loadDevicesCmd() tea.Cmd {
	return func() tea.Msg {
		devices, err := getAvailableDevices(context.Background())
		// Unlike the install picker, the tour reads every board's manifest
		// before it lists them: the bundle check below and the Orin flash mode
		// (tourNativeInstallArgs) come from it. A board whose manifest cannot
		// be read stays listed; its installer reports why.
		loadDeviceManifests(devices, fetchDeviceManifest)
		// The tour always passes --device-name, which a bundle-flashed board
		// cannot apply, so offering one would guarantee a failure at the last
		// step.
		devices = slices.DeleteFunc(devices, func(d deviceInfo) bool {
			return installedFromFlashBundle(d)
		})
		return tourDevicesLoadedMsg{devices: devices, err: err}
	}
}

func scanLANDevicesCmd() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		devices, err := discovery.DiscoverLAN(ctx, 8*time.Second)
		return tourLANScanDoneMsg{devices: devices, err: err}
	}
}

func scanWifiCmd() tea.Cmd {
	return func() tea.Msg {
		networks, err := scanLocalWifiNetworks(context.Background())
		return tourWifiScanDoneMsg{networks: networks, err: err}
	}
}

func detectWifiCmd() tea.Cmd {
	return func() tea.Msg {
		ssid := detectCurrentWiFiSSID()
		password := ""
		if ssid != "" && supportsKeychainLookup {
			password, _ = lookupKeychainPassword(ssid)
		}
		return tourWifiDetectedMsg{ssid: ssid, password: password}
	}
}

func rescanDrivesAfter(d time.Duration) tea.Cmd {
	return func() tea.Msg {
		time.Sleep(d)
		return tourDriveRescanMsg{}
	}
}

func (m tourWizardModel) cmdDiscoveryCheck() tea.Cmd {
	target := strings.ToLower(m.targetName)
	if target == "" {
		target = strings.ToLower(m.hostname)
	}
	return func() tea.Msg {
		if !m.discoveryStarted.IsZero() && time.Since(m.discoveryStarted) > 2*time.Minute {
			text := fmt.Sprintf("could not verify %q within two minutes; check power and networking, then run 'wendy discover' (accept USB setup on Linux) or 'wendy install verify --address <name-or-IP>'. Restart with 'wendy tour --hardware' and choose an already installed device", target)
			cause := fmt.Errorf("could not verify %q within two minutes; check power and networking. Accept USB setup on Linux when discovering", target)
			address := m.hostname
			if address == "" && target != "" {
				address = target + ".local"
			}
			if address == "" {
				address = "<name-or-IP>"
			}
			quote := agentdial.ShellQuoteArg
			if runtime.GOOS == "windows" {
				quote = powershellSingleQuote
			}
			return tourDiscoveryErrorMsg{err: withNextStepsText(cause, text,
				"wendy discover", "wendy install verify --address "+quote(address))}
		}
		parent := m.ctx
		if parent == nil {
			parent = context.Background()
		}
		select {
		case <-parent.Done():
			return tourDiscoveryErrorMsg{err: ErrUserCancelled}
		case <-time.After(time.Second):
		}
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		// A supplied address must work even when multicast discovery is blocked.
		address := m.hostname
		if address == "" && target != "" {
			address = target + ".local"
		}
		if address != "" {
			opts := onboarding.VerifyOptions{Address: address, Timeout: 3 * time.Second}
			if m.installedByTour && m.selected != nil {
				opts.OSVersion = m.selected.LatestVersion
				opts.DeviceType = m.selected.Key
			}
			v, err := bootcheck.Verify(ctx, opts, connectMCPDevice)
			if err == nil && v.Verified {
				return tourDiscoveryFoundMsg{addr: address, name: target}
			}
		}
		devices, _ := discovery.DiscoverLAN(ctx, 5*time.Second)
		for _, d := range devices {
			name := strings.ToLower(d.DisplayName)
			hostname := strings.ToLower(strings.TrimSuffix(d.Hostname, ".local"))
			ipAddress := strings.ToLower(d.IPAddress)
			if name == target || hostname == target || ipAddress == target {
				// Discovery is a candidate, not proof that the expected agent booted.
				opts := onboarding.VerifyOptions{Address: preferredLANAddress(d), Timeout: 3 * time.Second}
				if m.installedByTour && m.selected != nil {
					opts.OSVersion = m.selected.LatestVersion
					opts.DeviceType = m.selected.Key
				}
				v, e := bootcheck.Verify(parent, opts, connectMCPDevice)
				if e == nil && v.Verified {
					return tourDiscoveryFoundMsg{addr: opts.Address, name: d.DisplayName}
				}
			}
		}
		return tourDiscoveryTickMsg{}
	}
}

func (m tourWizardModel) cmdRunOSInstall() tea.Cmd {
	exePath, err := os.Executable()
	if err != nil {
		return func() tea.Msg { return tourOSInstallDoneMsg{err: err} }
	}

	args := []string{
		"os", "install",
		"--device-type", m.selected.Key,
		"--version", m.selected.LatestVersion,
		"--device-name", m.deviceName,
		"--force",
	}
	if m.selDrive != nil {
		args = append(args, "--drive", m.selDrive.DevicePath)
	}
	if m.wifiSSID != "" {
		args = append(args, "--wifi-ssid", m.wifiSSID)
		if m.wifiPass != "" {
			args = append(args, "--wifi-password", m.wifiPass)
		}
	} else {
		args = append(args, "--no-wifi")
	}

	cmd := exec.CommandContext(m.ctx, exePath, args...)
	cmd.Env = append(os.Environ(), "WENDY_TELEMETRY_ATTEMPT_ID="+analytics.AttemptID(m.ctx), "WENDY_TELEMETRY_ENTRYPOINT=tour")
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		return tourOSInstallDoneMsg{err: tourChildError(m.ctx, err)}
	})
}

func (m tourWizardModel) cmdRunProject() tea.Cmd {
	exePath, err := os.Executable()
	if err != nil {
		return func() tea.Msg { return tourRunDoneMsg{err: err} }
	}

	deviceAddr := strings.TrimSpace(m.foundAddr)
	if deviceAddr == "" {
		deviceAddr = strings.TrimSpace(m.hostname)
	}
	if deviceAddr == "" {
		target := strings.TrimSpace(m.targetName)
		if net.ParseIP(target) != nil {
			deviceAddr = target
		} else {
			deviceAddr = target + ".local"
		}
	}

	cmd := exec.CommandContext(m.ctx, exePath, "run", "--device", deviceAddr, "--detach")
	cmd.Env = append(os.Environ(), "WENDY_TELEMETRY_ATTEMPT_ID="+analytics.AttemptID(m.ctx), "WENDY_TELEMETRY_ENTRYPOINT=tour")
	cmd.Dir = m.projectPath
	return tea.ExecProcess(cmd, func(err error) tea.Msg {
		return tourRunDoneMsg{err: tourChildError(m.ctx, err)}
	})
}

func (m tourWizardModel) cmdCheckAITools() tea.Cmd {
	return func() tea.Msg {
		claudePath, _ := exec.LookPath("claude")
		codexPath, _ := exec.LookPath("codex")
		return tourAICheckDoneMsg{claudePath: claudePath, codexPath: codexPath}
	}
}

func runMCPSetupCmd() tea.Cmd {
	return func() tea.Msg {
		return tourMCPSetupDoneMsg{results: setupMCPForAllTools()}
	}
}

func fetchTourTemplatesCmd() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		meta, err := fetchRepoMeta(ctx, "")
		return tourTemplateFetchDoneMsg{meta: meta, err: err}
	}
}

func (m tourWizardModel) downloadTourTemplateCmd() tea.Cmd {
	tmpl := m.selectedTemplate
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		files, manifest, err := downloadTemplateArchive(ctx, langPython, tmpl, "", nil)
		return tourTemplateDownloadDoneMsg{files: files, manifest: manifest, err: err}
	}
}

// ─── project creation ─────────────────────────────────────────────────────────

// resolveProjectBaseDir returns the parent directory that sample projects are
// scaffolded into. When projectBaseDir is set (tests inject a temp dir) it is
// used as-is; otherwise it defaults to the user's ~/Documents.
func (m *tourWizardModel) resolveProjectBaseDir() (string, error) {
	if m.projectBaseDir != "" {
		return m.projectBaseDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding home directory: %w", err)
	}
	return filepath.Join(home, "Documents"), nil
}

func (m *tourWizardModel) createPythonProject() error {
	docs, err := m.resolveProjectBaseDir()
	if err != nil {
		return err
	}

	appID := "sh.wendy.hello"
	if m.deviceName != "" {
		appID = fmt.Sprintf("sh.wendy.hello.%s", m.deviceName)
	}
	m.projectID = appID

	// Find a non-conflicting directory name.
	base := filepath.Join(docs, "wendy-hello")
	dir := base
	for i := 1; ; i++ {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			break
		}
		dir = fmt.Sprintf("%s-%d", base, i)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating project directory: %w", err)
	}

	files := map[string]string{
		"wendy.json":       fmt.Sprintf(tourWendyJSONTemplate, appID),
		"app.py":           tourAppPy,
		"Dockerfile":       tourDockerfile,
		"requirements.txt": tourRequirements,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
	}

	m.projectPath = dir
	return nil
}

func (m *tourWizardModel) createProjectFromTemplate() error {
	docs, err := m.resolveProjectBaseDir()
	if err != nil {
		return err
	}

	appID := "sh.wendy.hello"
	if m.deviceName != "" {
		appID = fmt.Sprintf("sh.wendy.hello.%s", m.deviceName)
	}
	m.projectID = appID

	baseName := m.selectedTemplate
	if baseName == "" {
		baseName = "wendy-hello"
	}
	base := filepath.Join(docs, baseName)
	dir := base
	for i := 1; ; i++ {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			break
		}
		dir = fmt.Sprintf("%s-%d", base, i)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating project directory: %w", err)
	}

	vals := map[string]interface{}{"APP_ID": appID}
	if m.templateManifest != nil {
		for _, v := range m.templateManifest.Variables {
			if v.Name == "APP_ID" {
				continue
			}
			if v.Default != nil {
				vals[v.Name] = v.Default
			}
		}
	}

	if err := renderAndWriteTemplate(m.templateFiles, dir, appID, m.selectedTemplate, vals, false); err != nil {
		return fmt.Errorf("writing template files: %w", err)
	}

	m.projectPath = dir
	return nil
}

// ─── platform helpers ─────────────────────────────────────────────────────────

func detectCurrentWiFiSSID() string {
	switch runtime.GOOS {
	case "darwin":
		for _, iface := range []string{"en0", "en1", "en2", "en3"} {
			out, err := exec.Command("/usr/sbin/networksetup", "-getairportnetwork", iface).Output()
			if err != nil {
				continue
			}
			line := strings.TrimSpace(string(out))
			if after, found := strings.CutPrefix(line, "Current Wi-Fi Network: "); found && after != "" {
				return after
			}
		}
	case "linux":
		if out, err := exec.Command("iwgetid", "-r").Output(); err == nil {
			if ssid := strings.TrimSpace(string(out)); ssid != "" {
				return ssid
			}
		}
		out, err := exec.Command("sh", "-c",
			"nmcli -t -f active,ssid dev wifi 2>/dev/null | grep '^yes:' | head -1 | cut -d: -f2").Output()
		if err == nil {
			if ssid := strings.TrimSpace(string(out)); ssid != "" {
				return ssid
			}
		}
	case "windows":
		out, err := exec.Command("netsh", "wlan", "show", "interfaces").Output()
		if err != nil {
			return ""
		}
		return parseNetshSSID(string(out))
	}
	return ""
}

// parseNetshSSID extracts the SSID value from the output of
// `netsh wlan show interfaces`. The output contains many "<label> : <value>"
// lines; we want the first one whose label is exactly "SSID" (the "BSSID" line
// must not match). Returns "" if no SSID line is present or the value is empty.
func parseNetshSSID(out string) string {
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "SSID") {
			continue
		}
		rest := strings.TrimLeft(line[len("SSID"):], " \t")
		if !strings.HasPrefix(rest, ":") {
			continue
		}
		if ssid := strings.TrimSpace(rest[1:]); ssid != "" {
			return ssid
		}
	}
	return ""
}

// deviceUsesNVMe returns true for devices that boot from NVMe rather than SD.
func deviceUsesNVMe(key string) bool {
	nvmeDevices := []string{"jetson", "orin", "agx"}
	lower := strings.ToLower(key)
	for _, kw := range nvmeDevices {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// validateDeviceNameTour checks that a name is a valid device hostname.
func validateDeviceNameTour(name string) error {
	if len(name) < 3 || len(name) > maxDeviceNameLen {
		return fmt.Errorf("must be 3–%d characters", maxDeviceNameLen)
	}
	for i, c := range name {
		if c >= 'a' && c <= 'z' {
			continue
		}
		if (c >= '0' && c <= '9' || c == '-') && i > 0 {
			continue
		}
		return fmt.Errorf("lowercase letters, digits, and hyphens only; must start with a letter")
	}
	return nil
}

// ─── command entry point ──────────────────────────────────────────────────────

func newTourCmd() *cobra.Command {
	var simulator, hardware bool
	var project string
	cmd := &cobra.Command{
		Use:   "tour",
		Short: "Walk and program a simulated robot or set up your first physical device",
		Long:  "Watch a simulated Go2 walk, then follow an interactive guide to edit, deploy, and try your own robot app. You can also choose the physical-device setup wizard. The simulator downloads and builds its runtime on first use; subsequent runs reuse it.",
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			restoreHints := suppressTourProgressHints()
			defer restoreHints()
			if simulator && hardware {
				return errors.New("choose either --simulator or --hardware")
			}
			if project != "" && hardware {
				return errors.New("--project applies to --simulator")
			}
			if !simulator && !hardware {
				if !isInteractiveTerminal() {
					return errors.New("choose 'wendy tour --simulator' or run 'wendy tour --hardware' in an interactive terminal")
				}
				route, err := pickFromItems("What would you like to do?", []tui.PickerItem{
					{Name: "Walk a simulated robot (recommended)", Description: "A real Go2 simulation in your browser; no hardware or cloud account", Value: "simulator", SortKey: "0"},
					{Name: "Set up a physical device", Description: "Install WendyOS or connect an existing device", Value: "hardware", SortKey: "1"},
				})
				if err != nil {
					return err
				}
				simulator = route == "simulator"
			}
			if simulator {
				return runRobotTour(cmd, project)
			}
			if !isInteractiveTerminal() {
				return fmt.Errorf("wendy tour requires an interactive terminal")
			}
			ctx, cancel := context.WithCancel(analytics.WithEntrypoint(analytics.WithAttempt(cmd.Context()), "tour"))
			defer cancel()
			step := "prepare"
			tourStage(ctx, "physical", "journey_started", "started", nil, "prepare")
			defer func() { tourStage(ctx, "physical", "journey_completed", tourOutcome(runErr), runErr, step) }()
			m := newTourWizardModel()
			m.root = cmd.Root()
			m.ctx = ctx
			final, err := tui.RunProgram(tea.NewProgram(tourCommandScreenModel{tourWizardModel: m}, tea.WithAltScreen(), tea.WithContext(ctx)))
			if output, ok := final.(tourCommandScreenModel); ok {
				final = output.tourWizardModel
			}
			if result, ok := final.(tourWizardModel); ok && result.diagnosticStep != "" {
				step = result.diagnosticStep
			}
			if err != nil {
				if errors.Is(ctx.Err(), context.Canceled) {
					return ErrUserCancelled
				}
				return err
			}
			return tourModelResult(final)
		},
	}
	cmd.Flags().BoolVar(&simulator, "simulator", false, "Create or reuse a local Go2 VM, verify a bounded walk, and open its viewer")
	cmd.Flags().BoolVar(&hardware, "hardware", false, "Set up a physical device without commanding robot motion")
	cmd.Flags().StringVar(&project, "project", "", "Robot tour starter directory (default ~/Documents/wendy-robot-tour)")
	return cmd
}

func tourPhaseDiagnosticStep(phase tourPhase) string {
	switch phase {
	case phaseLoadDevices, phaseDeviceList, phaseOSInstalled, phaseExistingDeviceScan, phaseExistingDevicePicker, phaseEnterHostname:
		return "select_target"
	case phaseAptInstall, phaseStorageGuide, phaseDriveWait, phaseDeviceName, phaseWifiDetect, phaseWifiQuestion, phaseWifiScanLoading, phaseWifiNetworkPicker, phaseWifiPassword, phaseWifiManualSSID, phaseReadyToInstall, phaseInstalling, phaseNativeInstall:
		return "provision"
	case phaseBootInstructions, phaseDiscovering, phaseDeviceFound:
		return "first_boot"
	case phaseCreateProjectPrompt, phaseTemplateLoading, phaseTemplatePicker, phaseTemplateDownloading, phaseCreateProject:
		return "project"
	case phaseRunProject:
		return "deploy"
	case phaseSampleReadiness, phaseCloud, phaseDone:
		return "readiness"
	default:
		return "prepare"
	}
}

func tourModelResult(final tea.Model) error {
	result, ok := final.(tourWizardModel)
	if !ok {
		return fmt.Errorf("unexpected tour result %T", final)
	}
	if result.err != nil {
		return result.err
	}
	if result.phase != phaseCloud && result.phase != phaseDone {
		return ErrUserCancelled
	}
	return nil
}
