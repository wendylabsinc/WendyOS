package commands

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func newCloudTunnelCmd() *cobra.Command {
	var cloudGRPC string
	var deviceName string
	var brokerURL string

	cmd := &cobra.Command{
		Use:   "tunnel [<local-port>:<remote-port>[/udp]]",
		Short: "Forward a local TCP or UDP port to a port on a cloud-enrolled device",
		Long: "Listens on <local-port> and forwards each connection through the Wendy Cloud tunnel broker to <remote-port> on the target device.\n\n" +
			"Without a port mapping, prompts for one interactively. Non-interactive and --json invocations require an explicit port mapping.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var localPort, remotePort uint32
			var udp bool
			if len(args) > 0 {
				var err error
				if localPort, remotePort, udp, err = parseTunnelArg(args[0]); err != nil {
					return err
				}
			} else if jsonOutput || !isInteractiveTerminal() {
				return usageErrorf("provide a port mapping: 'wendy cloud tunnel <local-port>:<remote-port>[/udp]'")
			}
			// Resolve the session before prompting, so a missing login is
			// reported before the user types a mapping.
			auth, err := pickAuthEntry(cloudGRPC)
			if err != nil {
				return err
			}
			if len(args) == 0 {
				if localPort, remotePort, udp, err = promptTunnelMapping(cmd); err != nil {
					return err
				}
			}
			return cloudTunnelCommand(cmd.Context(), auth, effectiveDeviceName(deviceName), brokerURL, localPort, remotePort, udp)
		},
	}

	cmd.Flags().StringVar(&cloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint (optional when a default session is set via 'wendy auth use')")
	cmd.Flags().StringVar(&deviceName, "device", "", "Device name (skips interactive picker)")
	cmd.Flags().StringVar(&brokerURL, "broker-url", os.Getenv("WENDY_BROKER_URL"), "Tunnel broker host:port (default: cloud :443 endpoint, otherwise <cloud-host>:50052)")

	return cmd
}

// promptTunnelMapping asks for a port mapping until one parses. Ctrl+C, or a
// signal while the prompt is open, cancels quietly, as the device picker and
// the running tunnel do.
func promptTunnelMapping(cmd *cobra.Command) (localPort, remotePort uint32, udp bool, err error) {
	ctx := cmd.Context()
	mapping, err := tui.PromptText(
		"Port mapping",
		"local:remote or port (e.g. 8080:3000); add /udp for UDP",
		validateTunnelMapping,
		tea.WithContext(ctx),
		tea.WithInput(cmd.InOrStdin()),
		tea.WithOutput(cmd.OutOrStdout()),
	)
	if ctx.Err() != nil || errors.Is(err, tui.ErrCancelled) || errors.Is(err, tea.ErrInterrupted) {
		return 0, 0, false, ErrUserCancelled
	}
	if err != nil {
		return 0, 0, false, err
	}
	return parseTunnelArg(mapping)
}

// validateTunnelMapping is the prompt's validator. An empty submission asks
// for a mapping rather than reporting an invalid empty port.
func validateTunnelMapping(value string) error {
	if value == "" {
		return errors.New("enter a port mapping, e.g. 8080:3000")
	}
	_, _, _, err := parseTunnelArg(value)
	return err
}

// parseTunnelArg parses "localPort:remotePort" or "port", with an optional
// docker-style "/udp" (or explicit "/tcp") protocol suffix.
func parseTunnelArg(arg string) (localPort, remotePort uint32, udp bool, err error) {
	if i := strings.LastIndex(arg, "/"); i >= 0 {
		switch strings.ToLower(arg[i+1:]) {
		case "udp":
			udp = true
		case "tcp":
		default:
			return 0, 0, false, fmt.Errorf("unknown protocol %q (use tcp or udp)", arg[i+1:])
		}
		arg = arg[:i]
	}
	parts := strings.SplitN(arg, ":", 2)
	parse := func(s string) (uint32, error) {
		n, e := strconv.ParseUint(s, 10, 32)
		if e != nil || n == 0 || n > 65535 {
			return 0, fmt.Errorf("invalid port %q", s)
		}
		return uint32(n), nil
	}
	if len(parts) == 1 {
		p, e := parse(parts[0])
		return p, p, udp, e
	}
	lp, e := parse(parts[0])
	if e != nil {
		return 0, 0, false, e
	}
	rp, e := parse(parts[1])
	return lp, rp, udp, e
}

func cloudTunnelCommand(ctx context.Context, auth *config.AuthConfig, deviceName, brokerURL string, localPort, remotePort uint32, udp bool) error {
	cliLogln("Fetching device list from cloud...")
	asset, err := pickCloudDiscoveryDevice(ctx, auth, deviceName, brokerURL)
	if err != nil {
		return err
	}

	if asset.legacy == nil && brokerURL != "" {
		return fmt.Errorf("Cloud selects the authorized relay; --broker-url is supported only for legacy sessions")
	}
	return cliCloudTransport().Forward(ctx, auth, asset.transportAsset(), cloudtransport.ForwardOptions{
		LocalPort: localPort, RemotePort: remotePort, UDP: udp, BrokerURL: brokerURL,
		Ready: func(addr net.Addr) {
			prefix := ""
			if udp {
				prefix = "udp "
			}
			cliSuccess("Forwarding %s%s → %s:%d (via cloud)", prefix, addr, asset.GetName(), remotePort)
			cliLogln("Press Ctrl+C to stop.")
		},
		DialFailed: func(err error) { cliLogln("Cloud tunnel failed: %v", err) },
		Unanswered: func() {
			cliLogln("The device closed a connection to port %d without sending anything. Nothing may be listening on 127.0.0.1:%d on the device; an app that listens only on another address cannot be reached through the tunnel.", remotePort, remotePort)
		},
	})
}
