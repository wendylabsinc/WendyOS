package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"

	"github.com/wendylabsinc/wendy/go/internal/shared/operatormesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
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
				fmt.Fprintln(cmd.ErrOrStderr(), failureMessage+" Cleaning up...")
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
		if jsonOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Selector  string   `json:"selector"`
				Transport string   `json:"transport"`
				Carriers  []string `json:"carriers"`
			}{client.Host, "operator-attachment", client.OperatorCarriers})
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Wendy Net is enabled with %s.\n", strings.ToUpper(strings.Join(client.OperatorCarriers, ", ")))
		return err
	}}
}

// netConnectFailureMessage explains why connect is withdrawing its attempt.
func netConnectFailureMessage(reason error, wait time.Duration) string {
	switch {
	case errors.Is(reason, sessionbroker.ErrCarrierStartupTimeout):
		return fmt.Sprintf("Failed to start Wendy Net within %.0f seconds.", wait.Seconds())
	case errors.Is(reason, context.Canceled):
		return "Connecting to Wendy Net was canceled."
	default:
		return reason.Error()
	}
}

func newDeviceOperatorMeshDisconnectCmd() *cobra.Command {
	return &cobra.Command{Use: "disconnect", Short: "Disconnect this computer from Wendy Net", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return sessionbroker.DisconnectOperator(cmd.Context()) }}
}
