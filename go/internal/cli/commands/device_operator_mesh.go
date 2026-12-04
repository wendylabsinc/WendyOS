package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/operatormesh"
	"github.com/wendylabsinc/wendy/go/internal/cli/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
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
			return netConnectSettingsError(err)
		}
		auth, err := config.ResolveAuth(cfg, "", nil)
		if err != nil {
			if errors.Is(err, config.ErrMultipleSessions) {
				return netConnectDiagnostic{err, "Choose which account to use with 'wendy auth use', then run 'wendy net connect' again."}
			}
			return netConnectDiagnostic{err, "Sign in to your organization with 'wendy auth login', then run 'wendy net connect' again."}
		}
		if len(auth.Certificates) == 0 {
			return withNextSteps(errors.New("Wendy Net couldn’t verify your sign-in on this computer."), "Run 'wendy auth login' to sign in to your organization again.")
		}
		if !jsonOutput {
			fmt.Fprintf(cmd.ErrOrStderr(), "Checking how this computer can connect to Wendy Net (waiting up to %s)…\n", wait)
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), wait)
		defer cancel()
		client, err := sessionbroker.EnableOperatorAutomatic(ctx, auth.Certificates[0])
		if err != nil {
			if _, steps := sessionbroker.OperatorRecovery(err); len(steps) > 0 {
				return err
			}
			switch {
			case errors.Is(err, context.Canceled):
				return netConnectDiagnostic{err, "Connecting to Wendy Net was canceled."}
			case errors.Is(err, os.ErrPermission):
				return netConnectDiagnostic{err, "Wendy Net couldn’t access its settings. Check that your account can read and write your Wendy settings folder."}
			default:
				return netConnectDiagnostic{err, "Wendy Net couldn’t start on this computer. Try again. If it still fails, run 'wendy net connect --json' for details."}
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
	cmd.Flags().DurationVar(&timeout, "timeout", operatormesh.JoinSetupTimeout, "Maximum time to wait for all local carrier startup attempts (10s in an interactive terminal, 1m otherwise)")
	return cmd
}

func netConnectSettingsError(err error) error {
	file := "your Wendy settings file"
	if dir, dirErr := config.ConfigDir(); dirErr == nil {
		file = filepath.Join(dir, "config.json")
	}
	var syntax *json.SyntaxError
	var field *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &field) {
		return netConnectDiagnostic{err, "Wendy couldn’t read your settings. Check " + file + " for editing mistakes, or restore it from a backup."}
	}
	return netConnectDiagnostic{err, "Wendy couldn’t open your settings. Check that your account can read " + file + "."}
}

// Keep the underlying cause for exit status and --json diagnostics.
type netConnectDiagnostic struct {
	error
	message string
}

func (e netConnectDiagnostic) Unwrap() error      { return e.error }
func (e netConnectDiagnostic) CLIMessage() string { return tui.ErrorMessage(e.message) }

func newDeviceOperatorMeshDisconnectCmd() *cobra.Command {
	return &cobra.Command{Use: "disconnect", Short: "Disconnect this computer from Wendy Net", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return sessionbroker.DisconnectOperator(cmd.Context()) }}
}
