package commands

import (
	"context"
	"os"

	"github.com/spf13/cobra"
)

type cloudDeviceConfig struct {
	CloudGRPC  string
	DeviceName string
	BrokerURL  string
}

type cloudDeviceContextKey struct{}

func newCloudCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cloud",
		Short: "Manage Wendy Cloud resources",
	}

	cmd.AddGroup(
		&cobra.Group{ID: "auth", Title: "Authentication:"},
		&cobra.Group{ID: "devices", Title: "Devices:"},
		&cobra.Group{ID: "connectivity", Title: "Connectivity:"},
	)

	addToGroup := func(groupID string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = groupID
			cmd.AddCommand(c)
		}
	}

	// Authentication: the common Wendy Cloud auth flow surfaced under
	// `wendy cloud`. These reuse the same constructors as the (now hidden)
	// top-level `wendy auth` command; the advanced session commands
	// (refresh-certs, use, default) remain reachable only via `wendy auth`.
	addToGroup("auth",
		newAuthLoginCmd(),
		newAuthLogoutCmd(),
		newAuthStatusCmd(),
	)
	// Devices: enroll, discover, and operate cloud-connected devices. The
	// hidden `run` command stays registered (and runnable) but off the help
	// menu; it is hidden via its own constructor.
	addToGroup("devices",
		newCloudEnrollDeviceCmd(),
		newCloudDiscoverCmd(),
		newCloudDeviceCmd(),
		newCloudRunCmd(),
	)
	// Connectivity: networking helpers that reach a device through the cloud.
	addToGroup("connectivity",
		newCloudTunnelCmd(),
		newCloudPingCmd(),
		newCloudMCPCmd(),
	)
	return cmd
}

func newCloudDeviceCmd() *cobra.Command {
	var cloudGRPC string
	var brokerURL string

	cmd := newDeviceCmd()
	cmd.Short = "Manage WendyOS devices through Wendy Cloud"
	cmd.Long = "Mirror of 'wendy device', connecting through Wendy Cloud. The unenroll command removes the cloud enrollment directly and also works for offline devices."
	cmd.PersistentFlags().StringVar(&cloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint (optional when a default session is set via 'wendy auth use')")
	cmd.PersistentFlags().StringVar(&brokerURL, "broker-url", os.Getenv("WENDY_BROKER_URL"), "Tunnel broker host:port (default: cloud :443 endpoint, otherwise <cloud-host>:50052)")

	wrapCloudDeviceCommands(cmd, func(executing *cobra.Command) cloudDeviceConfig {
		return cloudDeviceConfig{
			CloudGRPC:  resolveCloudGRPCFlag(executing, cloudGRPC),
			DeviceName: deviceFlag,
			BrokerURL:  brokerURL,
		}
	})
	cmd.AddCommand(newCloudDeviceLTECmd())
	// Enrollment needs a direct LAN/USB path to a device that is not in Cloud
	// yet, so the mirror's copy of `wendy device enroll` stays off the help page.
	// It remains runnable (wrapCloudDeviceCommands leaves it on the local path),
	// and `wendy cloud enroll-device` is the visible alias under `wendy cloud`.
	for _, child := range cmd.Commands() {
		if child.Annotations[localEnrollmentAnnotation] == "true" {
			child.Hidden = true
		}
	}
	return cmd
}

// resolveCloudGRPCFlag reads --cloud-grpc from the command actually being run,
// falling back to the value bound to this group's persistent flag.
//
// `enroll`, `unenroll`, and `rename` declare their own local --cloud-grpc for
// the cloud-side cleanup they perform. A local flag shadows an inherited
// persistent one of the same name, so under `wendy cloud device` those three
// bound the user's value to their own variable and left this group's persistent
// flag empty. The endpoint documented on the parent was therefore impossible to
// set on exactly the three subcommands that talk to the cloud most.
//
// Looking the flag up on the executing command resolves whichever definition is
// in effect, so one --cloud-grpc means one thing regardless of where it is
// declared.
func resolveCloudGRPCFlag(executing *cobra.Command, fallback string) string {
	if executing == nil {
		return fallback
	}
	if f := executing.Flags().Lookup("cloud-grpc"); f != nil && f.Value.String() != "" {
		return f.Value.String()
	}
	return fallback
}

// effectiveDeviceName prefers a command's own --device value and falls back to the
// root's persistent --device.
//
// `cloud run` and `cloud tunnel` each declare a local --device bound to their own
// variable, which shadows the persistent one. Without this fallback the flag is
// position-dependent: `wendy cloud tunnel --device thor` is honoured while
// `wendy --device thor cloud tunnel` is silently ignored and falls through to the
// interactive picker.
func effectiveDeviceName(local string) string {
	if local != "" {
		return local
	}
	return deviceFlag
}

// localEnrollmentAnnotation marks a command that enrolls a device it reaches
// directly. The `wendy cloud device` mirror neither routes it through the cloud
// tunnel nor lists it in help.
const localEnrollmentAnnotation = "wendy.local-enrollment"

func wrapCloudDeviceCommands(cmd *cobra.Command, cfg func(*cobra.Command) cloudDeviceConfig) {
	// Enrollment provisions a local target before it can be reached through Cloud.
	if cmd.Annotations[localEnrollmentAnnotation] == "true" {
		return
	}
	if cmd.RunE != nil {
		runE := cmd.RunE
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			cmd.SetContext(context.WithValue(cmd.Context(), cloudDeviceContextKey{}, cfg(cmd)))
			return runE(cmd, args)
		}
	}
	if cmd.Run != nil {
		run := cmd.Run
		cmd.Run = func(cmd *cobra.Command, args []string) {
			cmd.SetContext(context.WithValue(cmd.Context(), cloudDeviceContextKey{}, cfg(cmd)))
			run(cmd, args)
		}
	}
	for _, child := range cmd.Commands() {
		wrapCloudDeviceCommands(child, cfg)
	}
}

func cloudDeviceConfigFromContext(ctx context.Context) (cloudDeviceConfig, bool) {
	cfg, ok := ctx.Value(cloudDeviceContextKey{}).(cloudDeviceConfig)
	return cfg, ok
}

func newCloudEnrollDeviceCmd() *cobra.Command {
	cmd := newDeviceEnrollCmd()
	cmd.Use = "enroll-device"
	cmd.Hidden = false
	cmd.Short = "Enroll the selected device in Wendy Cloud"
	cmd.Long = "Alias for 'wendy device enroll'. " + cmd.Long
	return cmd
}
