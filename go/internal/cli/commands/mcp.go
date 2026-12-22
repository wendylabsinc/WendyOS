package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/assets"
	climcp "github.com/wendylabsinc/wendy/go/internal/cli/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	wendymcp "github.com/wendylabsinc/wendy/go/internal/shared/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func newMCPCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "MCP server for AI assistant access to wendy devices",
	}
	cmd.AddCommand(newMCPServeCmd())
	cmd.AddCommand(newMCPSetupCmd())
	cmd.AddCommand(newMCPManifestCmd())
	return cmd
}

// newMCPManifestCmd prints the tool manifest published to service-protos
// (docs/relay-mcp-tools.json) for the hosted relay.
func newMCPManifestCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "manifest",
		Short:  "Print the MCP tool manifest JSON published for the hosted relay",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := wendymcp.Manifest()
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			return enc.Encode(m)
		},
	}
}

func newMCPServeCmd() *cobra.Command {
	var deviceFlag string
	var toolGroups []string
	var toolProfile string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the MCP server on stdio",
		Long:  "Start a Model Context Protocol server that exposes wendy device tools over stdio.\nConfigure your AI tool to run: wendy mcp serve\nOr run 'wendy mcp setup' to configure automatically.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := enterLocalMCPChannel(); err != nil {
				return err
			}
			srv, err := newMCPServer(deviceFlag, toolGroups)
			if err != nil {
				return err
			}
			if err = srv.SetToolProfile(toolProfile); err != nil {
				return err
			}
			return climcp.Start(cmd.Context(), srv)
		},
	}
	cmd.Flags().StringVarP(&deviceFlag, "device", "d", "", "Device name or IP:port to connect on startup")
	cmd.Flags().StringVar(&toolProfile, "tool-profile", "", "Task catalog: training, workflow, or experimental workflow-v1 (Wendy MCP V1; explicit startup target required)")
	cmd.Flags().StringSliceVar(&toolGroups, "tool-groups", []string{"core"}, "Advertised tools: core, setup, simulator, hardware, robotics, observability, cloud, all (comma-separated; groups can also be selected with wendy_tools)")
	return cmd
}

// newMCPServer builds the wendy MCP server shared by `wendy mcp serve` and
// `wendy cloud mcp`.
func newMCPServer(deviceFlag string, toolGroups []string) (*wendymcp.Server, error) {
	srv, err := newEmbeddedServer(deviceFlag, toolGroups)
	if err == nil {
		srv.SetCommandLauncher(climcp.Launch)
		srv.SetCLIUpdateChecker(checkCLIUpdateIfDue)
	}
	return srv, err
}

func newEmbeddedServer(deviceFlag string, toolGroups []string) (*wendymcp.Server, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	return embeddedServerForConfig(cfg, deviceFlag, toolGroups)
}

func embeddedServerForConfig(cfg *config.Config, deviceFlag string, toolGroups []string) (*wendymcp.Server, error) {
	// Long-lived: read credentials fresh rather than from the snapshot
	// loaded below (see wendymcp.EnableConfigReload).
	wendymcp.EnableConfigReload(config.Load)
	// The server outlives wendy-auth's one-hour access token: renew it per
	// RPC, as terminal commands do.
	wendymcp.SetDPoPTokenProvider(cliDPoPTokenProvider)
	srv := wendymcp.NewServer(cfg, connectMCPDevice, assets.FS)
	srv.SetWiFiSetupConnect(connectMCPWiFiDevice)
	srv.SetTransientConnectError(isTransientDeviceConnectError)
	srv.SetLoginRenewer(renewConnectionLogin)
	if err := srv.SetToolGroups(toolGroups); err != nil {
		return nil, err
	}
	srv.SetInstallationBackend(installationJobBackend())
	srv.SetSimulatorBackend(simulatorBackend())
	srv.SetProjectBackend(wendymcp.ProjectBackend{Run: runMCPProject, Validate: validateMCPProject, WaitReadyUnsupported: waitReadyUnsupportedForMCP})
	srv.SetLANDiscoverer(func(ctx context.Context, timeout time.Duration) ([]models.LANDevice, error) {
		return discovery.CollectLAN(ctx, cliLANStreamOptions(ctx), timeout)
	})
	srv.SetLoginStarter(mcpLoginStarter)
	srv.SetUSBSetupNotice(pendingUSBSetupNotice)
	address := mcpStartupDevice(deviceFlag)
	switch {
	case os.Getenv("WENDY_AGENT_SOCKET") != "":
		// Admin-entitled on-device container: connect over the local
		// agent socket regardless of any configured device. connectFn
		// (connectWithAutoTLS) honors WENDY_AGENT_SOCKET, so the address
		// passed here is ignored.
		srv.SetStartupConnect(func(connectCtx context.Context) {
			if err := srv.ConnectToOnStartup(connectCtx, ""); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: could not connect to agent socket: %v\n", err)
			}
		})
	case address != "":
		address = mcpStartupAddress(address)
		startupAddress := address
		srv.SetStartupConnect(func(connectCtx context.Context) {
			if err := srv.ConnectToOnStartup(connectCtx, startupAddress); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: could not connect to %s: %v\n", startupAddress, err)
			}
		})
	}
	return srv, nil
}

// isTransientDeviceConnectError reports a device connection that failed
// because nothing answered, as while the device reboots: a later attempt can
// succeed without anyone acting. A device that answered and refused this
// computer's login or the device's identity cannot, and neither can a missing
// login. ErrorClass checks those verdicts first, so they win.
func isTransientDeviceConnectError(err error) bool {
	switch ErrorClass(err) {
	case "device_unreachable", "device_offline":
		return true
	case "":
		return errors.Is(err, context.DeadlineExceeded) || isConnectionRefusedError(err) || isReachabilityTimeoutError(err)
	}
	return false
}

// enterLocalMCPChannel refuses a local MCP server when the session's realm
// turned Allow MCP off, then marks this process's signed Cloud calls, and
// those of the CLI children its tools start, as MCP_LOCAL. Only a resolvable
// session can be checked here; the cloud tools also check the session each
// call resolves to.
func enterLocalMCPChannel() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	if auth, err := config.ResolveAuth(cfg, "", nil); err == nil {
		if err := wendymcp.RealmAllowsMCP(auth); err != nil {
			return err
		}
	}
	return cloudrequest.SetChannel(cloudpbv2.RequestChannel_REQUEST_CHANNEL_MCP_LOCAL, "", "")
}

func mcpStartupAddress(address string) string {
	if _, matched, _ := parsePrivateDeviceAlias(address); matched {
		return address
	}
	if _, matched, _ := sessionbroker.ParseMeshSelector(address); matched {
		return address
	}
	if _, matched, _ := parseCloudDeviceSelector(address); matched {
		return address
	}
	if _, matched, err := simulatorName(address); matched || err != nil {
		return address
	}
	if _, _, err := net.SplitHostPort(address); err != nil {
		return hostPort(address, defaultAgentPort)
	}
	return address
}
