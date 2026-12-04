package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/operatormesh"
	"github.com/wendylabsinc/wendy/go/internal/cli/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Joining the local mesh is independent of selecting a destination device.
func newDeviceOperatorMeshConnectCmd() *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{Use: "connect", Short: "Start local Wendy Net carriers and keep discovering routers", Long: "Join Wendy Net from this computer using your selected sign-in profile. The CLI automatically finds and authenticates nearby routers over LAN and Bluetooth, can keep multiple connections, and stays connected between commands. Use wendy discover to choose a destination device. No router address or Bluetooth identifier is needed. Run wendy net disconnect to leave the mesh.", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		wait := timeout
		if !cmd.Flags().Changed("timeout") && !jsonOutput && isInteractiveTerminal() {
			wait = 10 * time.Second
		}
		if wait <= 0 || wait > operatormesh.JoinSetupTimeout {
			return usageErrorf("--timeout must be greater than zero and at most %s", operatormesh.JoinSetupTimeout)
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		auth, err := config.ResolveAuth(cfg, "", nil)
		if err != nil {
			return err
		}
		if len(auth.Certificates) == 0 {
			return fmt.Errorf("the selected sign-in profile has no certificate for joining Wendy Net; run 'wendy auth login' for your organization")
		}
		if !jsonOutput {
			fmt.Fprintf(cmd.ErrOrStderr(), "Starting local Wendy Net carriers (waiting up to %s)…\n", wait)
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), wait)
		defer cancel()
		client, err := sessionbroker.EnableOperatorAutomatic(ctx, auth.Certificates[0])
		if err != nil {
			return err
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
	cmd.Flags().DurationVar(&timeout, "timeout", operatormesh.JoinSetupTimeout, "Maximum time to wait for all local carrier startup attempts (10s in an interactive terminal, 1m otherwise)")
	return cmd
}

func newDeviceOperatorMeshDisconnectCmd() *cobra.Command {
	return &cobra.Command{Use: "disconnect", Short: "Disconnect this computer from Wendy Net", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return sessionbroker.DisconnectOperator(cmd.Context()) }}
}
