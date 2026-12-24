package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/netmesh/carriers"
	"github.com/wendylabsinc/wendy/go/internal/cli/operatormesh"
	"github.com/wendylabsinc/wendy/go/internal/cli/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Joining the local mesh is independent of selecting a destination device.
func newDeviceOperatorMeshConnectCmd() *cobra.Command {
	return &cobra.Command{Use: "connect", Short: "Start local Wendy Net carriers and keep discovering routers", Long: "Join Wendy Net from this computer using your selected sign-in profile. The CLI automatically finds and authenticates nearby routers over LAN, Bluetooth, and native Lite USB, can keep multiple connections, and stays connected between commands. Use wendy discover to choose a destination device. No router address or Bluetooth identifier is needed. Run wendy net disconnect to leave the mesh.", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		wait := operatormesh.JoinSetupTimeout
		if !jsonOutput && isInteractiveTerminal() {
			wait = 10 * time.Second
		}
		cfg, err := loadCLISettings()
		if err != nil {
			return err
		}
		auth, err := config.ResolveAuth(cfg, "", nil)
		if err != nil {
			if errors.Is(err, config.ErrMultipleSessions) {
				return cliDiagnostic{err, "Choose which account to use with 'wendy auth use', then run 'wendy net connect' again."}
			}
			return cliDiagnostic{err, "Sign in to your organization with 'wendy auth login', then run 'wendy net connect' again."}
		}
		if len(auth.Certificates) == 0 {
			return withNextSteps(errors.New("Wendy Net couldn’t verify your sign-in on this computer."), "Run 'wendy auth login' to sign in to your organization again.")
		}
		if !jsonOutput {
			fmt.Fprintf(cmd.ErrOrStderr(), "Checking how this computer can connect to Wendy Net (waiting up to %s)…\n", wait)
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), wait)
		defer cancel()
		var failureMessage string
		client, err := sessionbroker.EnableOperatorAutomatic(ctx, auth.Certificates[0], func(reason error) {
			failureMessage = netConnectFailureMessage(reason, wait)
			if !jsonOutput {
				fmt.Fprintln(cmd.ErrOrStderr(), failureMessage+"\nCleaning up...")
			}
		})
		if err != nil {
			if jsonOutput && failureMessage != "" {
				return fmt.Errorf("%s %w", failureMessage, err)
			}
			if _, steps := sessionbroker.OperatorRecovery(err); len(steps) > 0 {
				return err
			}
			switch {
			case errors.Is(err, context.Canceled):
				return cliDiagnostic{err, "Connecting to Wendy Net was canceled."}
			case errors.Is(err, os.ErrPermission):
				return cliDiagnostic{err, "Wendy Net couldn’t access its settings. Check that your account can read and write your Wendy settings folder."}
			default:
				return cliDiagnostic{err, "Wendy Net couldn’t start on this computer. Try again. If it still fails, run 'wendy net connect --json' for details."}
			}
		}
		defer client.Close()
		return printOperatorConnect(cmd, client)
	}}
}

func carrierNames(names []string) string {
	return strings.ToUpper(strings.Join(names, ", "))
}

func unavailableSummary(names []string, reasons map[string]string) string {
	if len(reasons) == 0 {
		return "Unavailable carriers: " + carrierNames(names) + "."
	}
	var text strings.Builder
	text.WriteString("Unavailable carriers:")
	for _, name := range names {
		fmt.Fprintf(&text, "\n  %s", strings.ToUpper(name))
		if detail := carriers.ReasonDetail(reasons[name]); detail != "" {
			text.WriteString("  " + detail)
		}
	}
	return text.String()
}

func printOperatorConnect(cmd *cobra.Command, client *grpcclient.AgentConnection) error {
	if jsonOutput {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
			Selector  string `json:"selector"`
			Transport string `json:"transport"`
			grpcclient.OperatorCarrierStatus
		}{client.Host, "operator-attachment", client.OperatorCarrierStatus})
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Wendy Net is enabled with %s.\n", carrierNames(client.OperatorCarriers))
	if len(client.PendingCarriers) > 0 {
		fmt.Fprintf(&out, "Carriers still starting in the background: %s.\n", carrierNames(client.PendingCarriers))
	}
	if len(client.UnavailableCarriers) > 0 {
		fmt.Fprintln(&out, unavailableSummary(client.UnavailableCarriers, client.CarrierReasons))
	}
	if len(client.PendingCarriers) > 0 {
		out.WriteString("Monitor startup with 'wendy net status --local-cli'.\n")
	}
	_, err := fmt.Fprint(cmd.OutOrStdout(), out.String())
	return err
}

var readLocalOperatorStatus = sessionbroker.ReadOperatorStatus

func showOperatorStatus(cmd *cobra.Command) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Second)
	defer cancel()
	view, err := readLocalOperatorStatus(ctx)
	if err != nil {
		return err
	}
	if jsonOutput {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(view)
	}
	if view.OperatorCarriers == nil && len(view.PendingCarriers)+len(view.UnavailableCarriers) == 0 {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "Wendy Net is enabled. Waiting for carrier status.")
		return err
	}
	out := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 3, ' ', 0)
	fmt.Fprintln(out, "Wendy Net is enabled.")
	fmt.Fprintln(out)
	header := "Carrier\tState"
	if len(view.CarrierReasons) > 0 {
		header += "\tDetails"
	}
	fmt.Fprintln(out, header)
	for _, group := range []struct {
		names []string
		state string
	}{
		{view.OperatorCarriers, "Ready"},
		{view.PendingCarriers, "Starting"},
		{view.UnavailableCarriers, "Unavailable"},
	} {
		for _, name := range group.names {
			fmt.Fprintf(out, "%s\t%s", strings.ToUpper(name), group.state)
			if len(view.CarrierReasons) > 0 {
				fmt.Fprint(out, "\t"+carriers.ReasonDetail(view.CarrierReasons[name]))
			}
			fmt.Fprintln(out)
		}
	}
	fmt.Fprintf(out, "\nAuthenticated peers: %d\n", view.AuthenticatedPeers)
	return out.Flush()
}

// netConnectFailureMessage explains why connect is withdrawing its attempt.
func netConnectFailureMessage(reason error, wait time.Duration) string {
	message := reason.Error()
	switch {
	case errors.Is(reason, sessionbroker.ErrCarrierStartupTimeout):
		message = fmt.Sprintf("Failed to start Wendy Net within %.0f seconds.", wait.Seconds())
	case errors.Is(reason, context.Canceled):
		return "Connecting to Wendy Net was canceled."
	}
	pending, unavailable, reasons := sessionbroker.OperatorCarrierChecks(reason)
	if len(pending) > 0 {
		message += "\nStill waiting for: " + carrierNames(pending) + "."
	}
	if len(unavailable) > 0 {
		message += "\n" + unavailableSummary(unavailable, reasons)
	}
	return message
}

func newDeviceOperatorMeshDisconnectCmd() *cobra.Command {
	return &cobra.Command{Use: "disconnect", Short: "Disconnect this computer from Wendy Net", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return sessionbroker.DisconnectOperator(cmd.Context()) }}
}
