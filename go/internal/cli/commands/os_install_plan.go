//go:build darwin || linux || windows

package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/bootcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

func newOSInstallPlanCmd() *cobra.Command {
	var o onboarding.Options
	cmd := &cobra.Command{Use: "plan", Short: "Describe an installation without writing disks (JSON)", Args: cobra.NoArgs,
		// Planning needs only the public manifest and host inventory. Do not run
		// config migration, MCP auto-setup or analytics initialization here.
		PersistentPreRunE:  func(*cobra.Command, []string) error { return nil },
		PersistentPostRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := installjobs.Plan(installjobs.WithInventoryWarnings(cmd.Context(), cmd.ErrOrStderr()), o)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(p)
		},
	}
	cmd.Flags().StringVar(&o.DeviceType, "device-type", "", "Board type, unitree-g1, or linux-desktop")
	cmd.Flags().StringVar(&o.Carrier, "carrier", "", "Jetson carrier: developer-kit (custom carriers require their vendor guide)")
	cmd.Flags().StringVar(&o.Version, "version", "", "Exact WendyOS release (default latest stable)")
	cmd.Flags().StringVar(&o.Storage, "storage", "", "Target storage: sd, nvme, or emmc")
	cmd.Flags().StringVar(&o.Drive, "drive", "", "Exact host drive path from list-drives")
	cmd.Flags().BoolVar(&o.RootfsOnly, "rootfs-only", false, "Plan a rootfs write without changing Orin boot firmware")
	return cmd
}

func newOSInstallVerifyCmd() *cobra.Command {
	o := onboarding.VerifyOptions{Timeout: 15 * time.Second}
	cmd := &cobra.Command{Use: "verify", Short: "Check first boot at an explicit address (JSON)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Getenv("WENDY_AGENT_SOCKET") != "" {
				return fmt.Errorf("run installation verification from the host, without WENDY_AGENT_SOCKET overriding the target")
			}
			v, err := bootcheck.Verify(cmd.Context(), o, connectMCPDevice)
			if err != nil {
				return err
			}
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(v); err != nil {
				return err
			}
			if !v.Verified {
				return fmt.Errorf("installation verification failed; see the JSON problems field")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&o.Address, "address", "", "Explicit device hostname, IP:port, or cloud selector")
	cmd.Flags().StringVar(&o.OSVersion, "expected-os-version", "", "Require the installed WendyOS version")
	cmd.Flags().StringVar(&o.DeviceType, "expected-device-type", "", "Require the reported WendyOS board type")
	cmd.Flags().StringVar(&o.PublicKey, "expected-public-key", "", "Require a previously recorded device identity")
	cmd.Flags().BoolVar(&o.RequireEnrollment, "require-enrollment", false, "Fail unless cloud enrollment is verified")
	cmd.Flags().DurationVar(&o.Timeout, "timeout", o.Timeout, "RPC deadline, at most one minute")
	return cmd
}
