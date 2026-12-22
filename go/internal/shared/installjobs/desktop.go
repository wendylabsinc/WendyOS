package installjobs

import "fmt"

const (
	// LinuxDesktopValue identifies an existing Linux system that needs only the agent.
	LinuxDesktopValue    = "linux-desktop"
	linuxDesktopAgentURL = "https://install.wendy.dev/agent.sh"

	// LinuxDesktopMachineLabel selects network access in DesktopCommand.
	LinuxDesktopMachineLabel = "Linux machine"

	// linuxDesktopNetworkAccessArgs opts a Linux install into network access.
	// These instructions set up a machine managed from another computer, but a
	// fresh agent.sh install otherwise keeps the agent local-only, hidden from
	// discovery and without a cloud relay. agent.sh rejects the flag on macOS,
	// where the app asks on first launch instead.
	linuxDesktopNetworkAccessArgs = " -s -- --network-access network"
)

// DesktopCommand returns the runnable, single-line agent.sh install
// command — the form copied to the clipboard so it pastes and runs directly.
// Only the Linux form opts into network access.
func DesktopCommand(token, cloudHost, machineLabel string) string {
	args := ""
	if machineLabel == LinuxDesktopMachineLabel {
		args = linuxDesktopNetworkAccessArgs
	}
	if token == "" {
		return fmt.Sprintf("curl -fsSL %s | bash%s", linuxDesktopAgentURL, args)
	}
	return fmt.Sprintf("curl -fsSL %s | WENDY_ENROLLMENT_TOKEN=%s WENDY_CLOUD_HOST=%s bash%s",
		linuxDesktopAgentURL, token, cloudHost, args)
}
