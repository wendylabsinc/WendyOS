package commands

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	"github.com/wendylabsinc/wendy/go/internal/supervisor"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"golang.org/x/term"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcpeer "google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func newDeviceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "device",
		Short: "Manage WendyOS devices",
	}

	cmd.AddGroup(
		&cobra.Group{ID: "monitor", Title: "Monitoring:"},
		&cobra.Group{ID: "apps", Title: "Applications:"},
		&cobra.Group{ID: "manage", Title: "Device Management:"},
		&cobra.Group{ID: "hardware", Title: "Hardware & Connections:"},
	)

	addToGroup := func(groupID string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = groupID
			cmd.AddCommand(c)
		}
	}

	addToGroup("monitor",
		newDeviceLogsCmd(),
		newDeviceOSLogsCmd(),
		newDeviceDashboardCmd(),
		newTopCmd(),
		newComputeStatusCmd(),
	)
	addToGroup("apps",
		newAppsCmd(),
		newROS2Cmd(),
		newFoxgloveCmd(),
		newDeviceCacheCmd(),
		newVolumesCmd(),
	)
	addToGroup("manage",
		newDeviceInfoCmd(),
		newDriversCmd(),
		newDeviceAttachCmd(),
		newDeviceShellCmd(),
		newDeprecatedDeviceVersionCmd(),
		newDeviceUnpinCmd(),
		newDeviceAccessCmd(),
		newDeviceKeysCmd(),
		newDeviceBuildHostCmd(),
		newRemovedDeviceDefaultCmd("set-default"),
		newRemovedDeviceDefaultCmd("get-default"),
		newRemovedDeviceDefaultCmd("unset-default"),
		newDeviceSetupCmd(),
		newDeviceEnrollCmd(),
		newDeviceUnenrollCmd(),
		newDeviceEnrollmentStatusCmd(),
		newDeviceRenameCmd(),
		newDevicePowerModeCmd(),
		newDeviceRebootCmd(),
		newDeviceUpdateCmd(),
		newLegacyDeviceLocalMeshCmd(),
		newDeviceSyncTimeCmd(),
	)
	addToGroup("hardware",
		newDevicePairCmd(),
		newDeviceSensorsCmd(),
		newDeviceUnpairCmd(),
		newWifiCmd(),
		newBluetoothCmd(),
		newAudioCmd(),
		newCameraCmd(),
		newHardwareCmd(),
	)
	// Hidden commands stay registered (and runnable) but are kept off the help
	// menu; they are hidden via their own constructors.
	addToGroup("manage",
		newDeviceTelemetryStreamCmd(),
		newPsCmd(),
		newDeviceListCmd(),
		newDevicePushAgentCmd(),
	)

	return cmd
}

// newDeviceListCmd is a hidden alias for the top-level `wendy discover`
// command, so `wendy device list` reaches the same device-discovery flow that
// users may reach for out of habit. It reuses the discover command wholesale
// (flags, JSON output, USB-setup pre-flight) and only renames it and hides it
// from the `device` help listing.
func newDeviceListCmd() *cobra.Command {
	cmd := newDiscoverCmd()
	cmd.Use = "list"
	cmd.Aliases = []string{"ls"}
	cmd.Hidden = true
	return cmd
}

// newDevicePushAgentCmd uploads a locally-built agent binary to the device via
// the same UpdateAgent RPC `wendy device update` uses, bypassing the GitHub
// release fetch. Hidden: it is a developer/diagnostic tool for running a
// patched agent on a device (e.g. to capture verbose engine diagnostics),
// not part of the normal update workflow.
func newDevicePushAgentCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "push-agent <path-to-agent-binary>",
		Short:  "Upload a locally-built agent binary to the device (dev/diagnostic)",
		Args:   cobra.ExactArgs(1),
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := robotAgentMaintenanceContext(cmd.Context())
			binaryData, err := os.ReadFile(args[0])
			if err != nil {
				return fmt.Errorf("reading agent binary %q: %w", args[0], err)
			}

			conn, err := connectToAgent(ctx, SuppressUpdateCheck())
			if err != nil {
				return err
			}
			defer conn.Close()

			supervised := false
			if v, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{}); err == nil {
				supervised = v.GetSupervision() != nil
			}

			h := sha256.Sum256(binaryData)
			sha256Hex := hex.EncodeToString(h[:])
			fmt.Fprintf(os.Stderr, "Uploading %d bytes to %s...\n", len(binaryData), conn.Host)
			// An unconfirmed stream is expected — the agent restarts as the
			// binary lands — and the hash check below verifies what runs.
			unconfirmed := false
			if err := deviceUpdateUpload(ctx, conn.AgentService, binaryData, sha256Hex); err != nil {
				if !errors.Is(err, errAgentUpdateUnconfirmed) {
					return fmt.Errorf("uploading agent: %w", err)
				}
				unconfirmed = true
			}
			conn.Close()

			if supervised {
				// The supervisor's verdict is the outcome; it may already have
				// fallen back before the CLI reconnects.
				reconnect := func(ctx context.Context) (*grpcclient.AgentConnection, error) {
					return reconnectAgentAfterRestart(ctx, conn)
				}
				verdict, verdictConn, err := awaitAgentVerdict(ctx, nil, reconnect, sha256Hex, announceAgentCheck(os.Stderr))
				verdictConn.Close()
				if err != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "Approved: the device runs the uploaded agent (version %s).\n", verdict.Running)
				return nil
			}

			fmt.Fprint(os.Stderr, "Waiting for agent to restart...")
			newConn, err := reconnectAgentAfterRestart(ctx, conn)
			if err != nil {
				fmt.Fprintln(os.Stderr, " failed.")
				return fmt.Errorf("agent did not come back after update: %w", err)
			}
			defer newConn.Close()
			fmt.Fprintln(os.Stderr, " ready.")

			verified, err := verifyAgentAfterUpdate(ctx, newConn.AgentService, sha256Hex, "", agentVerifyWaitOptions{})
			if err != nil {
				return err
			}
			if verified.HashVerified {
				fmt.Fprintf(os.Stderr, "Verified: the device is running the uploaded binary (version %s).\n", verified.Version)
				return nil
			}
			// Without a reported hash nothing was proven. If the upload was
			// also never acked, "success" would be a guess — fail instead.
			if unconfirmed {
				return fmt.Errorf("the upload was never confirmed and the agent (version %s) does not report a binary hash; "+
					"cannot tell whether the push landed — check the device", verified.Version)
			}
			fmt.Fprintf(os.Stderr, "Agent restarted (version %s). It does not report a binary hash, so the push could not be verified.\n", verified.Version)
			return nil
		},
	}
	return cmd
}

var resolveDeviceInfoTargetFn = resolveTarget

// Reading the persisted update record should not delay basic device info when
// an older or overloaded agent cannot answer this optional request.
const deviceInfoOSUpdateTimeout = 2 * time.Second

func newDeviceInfoCmd() *cobra.Command {
	return newDeviceInfoLikeCmd("info", false)
}

func newDeprecatedDeviceVersionCmd() *cobra.Command {
	return newDeviceInfoLikeCmd("version", true)
}

func newDeviceInfoLikeCmd(use string, deprecated bool) *cobra.Command {
	var checkUpdates bool
	var prerelease bool
	var readOnly bool

	cmd := &cobra.Command{
		Use:    use,
		Short:  "Show organization, agent version, OS, architecture, GPU, NPU, and hardware info for the target device",
		Hidden: deprecated,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if deprecated && !jsonOutput {
				if _, ok := cloudDeviceConfigFromContext(ctx); ok {
					cmd.PrintErrln("Warning: 'wendy cloud device version' is deprecated; use 'wendy cloud device info' instead.")
				} else {
					cmd.PrintErrln("Warning: 'wendy device version' is deprecated; use 'wendy device info' instead.")
				}
			}

			var target *SelectedDevice
			var err error
			if readOnly {
				var conn *grpcclient.AgentConnection
				conn, err = connectToAgent(ctx, ReadOnlyMonitoring())
				target = &SelectedDevice{Agent: conn}
			} else {
				target, err = resolveDeviceInfoTargetFn(ctx, IncludeBluetooth())
			}
			if err != nil {
				return err
			}
			defer target.Close()

			var agentVersion, osName, osVersion, cpuArch, deviceType, storageMedium, gpuVendor, jetpackVersion, cudaVersion, gpuArch, npuVendor string
			// Empty on agents predating the fields, on images without a build
			// stamp, and on the BLE/provider paths.
			var build osBuild
			var diskUsedBytes, diskTotalBytes *int64
			var memTotalBytes int64
			var cpuCount uint32
			var partitions []*agentpb.DiskPartition
			var containerStorage *agentpb.DiskPartition
			var gpuCapabilities []*agentpb.GpuCapabilities
			var npuBackends []string
			var netInterfaces []*agentpb.NetworkInterface
			var hasGPU, hasNPU bool
			var providerInfo *providers.ProviderDeviceInfo
			// nil for mains-powered devices, for agents predating the field,
			// and for the BLE/provider paths that never report one.
			var battery *agentpb.BatteryStats
			// nil off Jetson, on agents predating the field, and on the
			// BLE/provider paths.
			var powerMode *agentpb.PowerMode
			var osUpdateStatus *agentpb.GetOSUpdateStatusResponse
			var organization *deviceOrganizationInfo

			if target.Bluetooth != nil && target.Bluetooth.IsWendyAgent() {
				cliLogln("Connecting to %s via Bluetooth...", tui.Device(target.Bluetooth.DisplayName))
				bleClient, bleErr := connectBLEAgent(target.Bluetooth)
				if bleErr != nil {
					return bleErr
				}
				defer bleClient.Close()
				bleResp, bleErr := bleClient.AgentVersion()
				if bleErr != nil {
					return fmt.Errorf("getting agent version: %w", bleErr)
				}
				agentVersion = bleResp.GetVersion()
				osName = bleResp.GetOs()
				osVersion = bleResp.GetOsVersion()
				cpuArch = bleResp.GetCpuArchitecture()
			} else if target.Agent != nil {
				var resp *agentpb.GetAgentVersionResponse
				resp, osUpdateStatus, organization, err = fetchDeviceInfo(ctx, target.Agent)
				if err != nil {
					return err
				}
				agentVersion = resp.GetVersion()
				osName = resp.GetOs()
				osVersion = resp.GetOsVersion()
				build = osBuildOf(resp)
				cpuArch = resp.GetCpuArchitecture()
				deviceType = resp.GetDeviceType()
				storageMedium = resp.GetStorageMedium()
				hasGPU = resp.GetHasGpu()
				gpuVendor = resp.GetGpuVendor()
				jetpackVersion = resp.GetJetpackVersion()
				cudaVersion = resp.GetCudaVersion()
				gpuArch = resp.GetGpuArch()
				hasNPU = resp.GetHasNpu()
				npuVendor = resp.GetNpuVendor()
				npuBackends = resp.GetNpuBackends()
				diskUsedBytes = resp.DiskUsedBytes
				diskTotalBytes = resp.DiskTotalBytes
				memTotalBytes = resp.GetMemTotalBytes()
				cpuCount = resp.GetCpuCount()
				partitions = resp.GetPartitions()
				containerStorage = resp.GetContainerStorage()
				gpuCapabilities = resp.GetGpuCapabilities()
				netInterfaces = resp.GetNetworkInterfaces()
				battery = resp.GetBattery()
				powerMode = resp.GetPowerMode()
			} else if target.External != nil && target.Provider != nil {
				info, infoErr := target.Provider.GetDeviceInfo(ctx, *target.External)
				if infoErr != nil {
					return fmt.Errorf("getting device info: %w", infoErr)
				}
				if info == nil {
					return fmt.Errorf("selected device does not support this command")
				}
				agentVersion = info.AgentVersion
				osName = info.OS
				osVersion = info.OSVersion
				cpuArch = info.CPUArchitecture
				deviceType = info.DeviceType
				providerInfo = info
			} else {
				return fmt.Errorf("selected device does not support this command")
			}

			var latestVersion string
			if checkUpdates {
				if providerInfo != nil {
					return fmt.Errorf("update check is not supported for this device")
				}
				v, _, err := resolveAgentVersion(prerelease)
				if err != nil {
					return fmt.Errorf("checking for updates: %w", err)
				}
				latestVersion = v
			}

			if jsonOutput {
				out := map[string]any{
					"version":         agentVersion,
					"os":              osName,
					"osVersion":       osVersion,
					"cpuArchitecture": cpuArch,
					"deviceType":      deviceType,
					"cliVersion":      version.Version,
					"hasGpu":          hasGPU,
				}
				// As the device reports them; absent rather than empty.
				if build.label != "" {
					out["osBuild"] = build.label
				}
				if build.commit != "" {
					out["osCommit"] = build.commit
				}
				if organization != nil {
					out["organization"] = nil
					if organization.ID != "" {
						out["organization"] = organization
					}
				}
				if storageMedium != "" {
					out["storageMedium"] = storageMedium
				}
				if diskUsedBytes != nil && diskTotalBytes != nil {
					out["diskUsedBytes"] = *diskUsedBytes
					out["diskTotalBytes"] = *diskTotalBytes
				}
				if memTotalBytes > 0 {
					out["memTotalBytes"] = memTotalBytes
				}
				if cpuCount > 0 {
					out["cpuCount"] = cpuCount
				}
				if containerStorage != nil {
					out["containerStorage"] = map[string]any{"mountpoint": containerStorage.GetMountpoint(), "filesystem": containerStorage.GetFilesystem(), "device": containerStorage.GetDevice(), "usedBytes": containerStorage.GetUsedBytes(), "totalBytes": containerStorage.GetTotalBytes()}
				}
				if len(gpuCapabilities) > 0 {
					out["gpuCapabilities"] = gpuCapabilitiesJSON(gpuCapabilities)
				}
				if len(partitions) > 0 {
					parts := make([]map[string]any, len(partitions))
					for i, p := range partitions {
						parts[i] = map[string]any{
							"mountpoint": p.GetMountpoint(),
							"filesystem": p.GetFilesystem(),
							"device":     p.GetDevice(),
							"usedBytes":  p.GetUsedBytes(),
							"totalBytes": p.GetTotalBytes(),
						}
					}
					out["partitions"] = parts
				}
				if alert, ok := highDiskUsage(partitions, diskUsedBytes, diskTotalBytes, containerStorage); ok {
					out["diskWarning"] = map[string]any{
						"mountpoint":       alert.Mountpoint,
						"usedPercent":      alert.UsedPercent,
						"thresholdPercent": diskWarningThresholdPercent,
					}
				}
				if gpuVendor != "" {
					out["gpuVendor"] = gpuVendor
				}
				if jetpackVersion != "" {
					out["jetpackVersion"] = jetpackVersion
				}
				if cudaVersion != "" {
					out["cudaVersion"] = cudaVersion
				}
				if gpuArch != "" {
					out["gpuArch"] = gpuArch
				}
				out["hasNpu"] = hasNPU
				if npuVendor != "" {
					out["npuVendor"] = npuVendor
				}
				if len(npuBackends) > 0 {
					out["npuBackends"] = npuBackends
				}
				if len(netInterfaces) > 0 {
					ifaces := make([]map[string]any, len(netInterfaces))
					for i, iface := range netInterfaces {
						entry := map[string]any{
							"name":        iface.GetName(),
							"ipAddresses": iface.GetIpAddresses(),
						}
						// Absent rather than false/unknown: older agents
						// report none of these.
						if iface.GetIsDefaultRoute() {
							entry["isDefaultRoute"] = true
						}
						if iface.RouteMetric != nil {
							entry["routeMetric"] = iface.GetRouteMetric()
						}
						if c := connectivityLabel(iface.GetConnectivity()); c != "" {
							entry["connectivity"] = c
						}
						ifaces[i] = entry
					}
					out["networkInterfaces"] = ifaces
				}
				if b := batteryJSON(battery); b != nil {
					out["battery"] = b
				}
				if powerMode != nil {
					out["powerMode"] = powerModeJSON(powerMode)
				}
				if osUpdate := osUpdateJSON(osUpdateStatus); osUpdate != nil {
					out["osUpdate"] = osUpdate
				}
				if providerInfo != nil {
					if providerInfo.Board != "" {
						out["board"] = providerInfo.Board
					}
					out["wasmAppSupport"] = providerInfo.WasmAppSupport
					out["nativeAppSupport"] = providerInfo.NativeAppSupport
				}
				if checkUpdates {
					out["latestVersion"] = latestVersion
					out["updateAvailable"] = version.CompareVersions(latestVersion, agentVersion) > 0
				}
				data, err := json.MarshalIndent(out, "", "  ")
				if err != nil {
					return err
				}
				fmt.Println(string(data))
				return nil
			}

			fmt.Printf("%s %s\n", tui.Dim("Agent Version:"), tui.Value(agentVersion))
			if organization != nil {
				fmt.Printf("%s %s\n", tui.Dim("Organization:"), tui.Value(organization.label()))
			}
			fmt.Printf("%s %s\n", tui.Dim("OS:"), tui.Value(osName+" "+osVersionWithBuild(osVersion, build)))
			fmt.Printf("%s %s\n", tui.Dim("Architecture:"), tui.Value(cpuArch))
			if cpuCount > 0 {
				fmt.Printf("%s %s\n", tui.Dim("CPU Cores:"), tui.Value(fmt.Sprintf("%d", cpuCount)))
			}
			if memTotalBytes > 0 {
				fmt.Printf("%s %s\n", tui.Dim("Memory:"), tui.Value(formatBytes(memTotalBytes)))
			}
			if battery != nil {
				fmt.Printf("%s %s\n", tui.Dim("Battery:"), tui.Value(formatBatterySummary(battery)))
			}
			if powerMode != nil {
				fmt.Printf("%s %s\n", tui.Dim("Power Mode:"), tui.Value(powerModeLabel(powerMode)))
			}
			if deviceType != "" {
				fmt.Printf("%s %s\n", tui.Dim("Device Type:"), tui.Value(deviceType))
			}
			if providerInfo != nil {
				if board := strings.TrimSpace(tui.StripControl(ansi.Strip(providerInfo.Board))); board != "" {
					fmt.Printf("%s %s\n", tui.Dim("Board:"), tui.Value(board))
				}
			}
			if storageMedium != "" {
				fmt.Printf("%s %s\n", tui.Dim("Storage:"), tui.Value(storageMedium))
			}
			if len(partitions) > 0 || containerStorage != nil {
				fmt.Print(formatPartitionTable(partitions, containerStorage))
			} else if diskUsedBytes != nil && diskTotalBytes != nil {
				fmt.Printf("%s %s\n", tui.Dim("Disk Usage:"), tui.Value(formatDiskUsage(*diskUsedBytes, *diskTotalBytes)))
			}
			if alert, ok := highDiskUsage(partitions, diskUsedBytes, diskTotalBytes, containerStorage); ok {
				fmt.Println(tui.WarningMessage(diskUsageWarningText(alert)))
			}
			if len(netInterfaces) > 0 {
				fmt.Print(formatNetworkInterfaces(netInterfaces))
			}
			if hasGPU {
				vendor := gpuVendor
				if vendor == "" {
					vendor = "unknown"
				}
				fmt.Printf("%s %s\n", tui.Dim("GPU:"), tui.Value(vendor))
				if compute := formatGPUCompute(gpuCapabilities); compute != "" {
					fmt.Printf("%s %s\n", tui.Dim("GPU Compute:"), tui.Value(compute))
				}
				if jetpackVersion != "" {
					fmt.Printf("%s %s\n", tui.Dim("JetPack:"), tui.Value(jetpackVersion))
				}
				if cudaVersion != "" {
					fmt.Printf("%s %s\n", tui.Dim("CUDA:"), tui.Value(cudaVersion))
				}
				if gpuArch != "" {
					fmt.Printf("%s %s\n", tui.Dim("GPU Arch:"), tui.Value(gpuArch))
				}
			}
			if hasNPU {
				fmt.Printf("%s %s\n", tui.Dim("NPU:"), tui.Value(formatNPU(npuVendor, npuBackends)))
			}
			if providerInfo != nil {
				fmt.Printf("%s %s\n", tui.Dim("WASM Apps:"), tui.Value(yesNo(providerInfo.WasmAppSupport)))
				fmt.Printf("%s %s\n", tui.Dim("Native Apps:"), tui.Value(yesNo(providerInfo.NativeAppSupport)))
			}
			if block := formatOSUpdateInfo(osUpdateStatus); block != "" {
				fmt.Print(block)
			}
			fmt.Printf("%s %s\n", tui.Dim("CLI Version:"), tui.Value(version.Version))

			if providerInfo == nil {
				if agentBehindCLI(version.Version, agentVersion) {
					fmt.Println()
					fmt.Println(tui.WarningMessage("Agent is behind the CLI — run 'wendy device update' to update."))
				} else if cliBehindAgent(version.Version, agentVersion) {
					fmt.Println()
					fmt.Println(tui.WarningMessage("CLI is behind the agent — consider updating the CLI."))
				}
			}

			if checkUpdates {
				if version.CompareVersions(latestVersion, agentVersion) > 0 {
					fmt.Println()
					fmt.Printf("%s %s %s %s\n",
						tui.WarningMessage("Update available:"),
						tui.Value(latestVersion),
						tui.Dim("(you have"),
						tui.Value(agentVersion)+tui.Dim(")"),
					)
					fmt.Printf("%s %s\n", tui.Dim("Update with:"), tui.Command("wendy device update"))
				} else {
					fmt.Println("\nAgent is up to date.")
				}
			}

			return nil
		},
	}

	cmd.Flags().BoolVar(&checkUpdates, "check-updates", false, "Check for available agent updates on GitHub")
	cmd.Flags().BoolVar(&prerelease, "prerelease", false, "Include prerelease (nightly) builds when checking for updates")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "Observe an existing agent without starting VMs or managing updates")

	return cmd
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func newDeviceSetupCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "setup",
		Short:  "Interactive device setup: enroll, name, and configure WiFi",
		Long:   "Walks through enrollment (with device naming) and WiFi configuration for a new device.",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			conn, err := connectToAgent(ctx, SuppressProvisioningHint())
			if err != nil {
				return err
			}
			defer conn.Close()

			reader := bufio.NewReader(os.Stdin)

			// Step 1: Enroll (and name) the device.
			provResp, err := conn.ProvisioningService.IsProvisioned(ctx, &agentpb.IsProvisionedRequest{})
			if err != nil {
				return fmt.Errorf("checking enrollment status: %w", err)
			}

			if provResp.GetProvisioned() != nil {
				prov := provResp.GetProvisioned()
				fmt.Printf("Device is already enrolled (org: %s, asset: %d, cloud: %s).\n",
					orgLabel(prov.GetCloudHost(), prov.GetOrganizationId()), prov.GetAssetId(), prov.GetCloudHost())
			} else {
				fmt.Println("Device is not enrolled.")
				if loadCLICert() == nil {
					fmt.Println("You are not logged in to Wendy Cloud.")
					if confirmFn("Log in now?") {
						if loginErr := relogin(ctx, firstAuthEntryForRelogin()); loginErr != nil {
							return fmt.Errorf("login failed: %w", loginErr)
						}
					}
				}

				if auth := loadCLIAuth(); auth != nil {
					// Collect the device name before enrolling (name cannot be changed after).
					fmt.Print("Device name: ")
					line, _ := reader.ReadString('\n')
					deviceName := strings.TrimSpace(line)
					if deviceName == "" {
						return fmt.Errorf("device name is required")
					}
					if enrollErr := runEnrollDevice(ctx, conn, auth, deviceName, 0); enrollErr != nil {
						fmt.Printf("Enrollment failed: %v\n", enrollErr)
					}
				}
				fmt.Println()
			}

			// Step 2: WiFi setup.
			target := &SelectedDevice{Agent: conn}
			ssid, pickErr := pickWifiNetwork(ctx, target)
			if pickErr != nil {
				if errors.Is(pickErr, ErrUserCancelled) {
					fmt.Println("WiFi setup skipped.")
				} else {
					fmt.Printf("WiFi scan failed: %v\n", pickErr)
				}
			} else {
				fmt.Print("Password (leave empty for open networks): ")
				passwordBytes, readErr := term.ReadPassword(int(os.Stdin.Fd()))
				fmt.Println()
				if readErr != nil {
					fmt.Printf("Failed to read password: %v\n", readErr)
				} else {
					password := strings.TrimSpace(string(passwordBytes))
					fmt.Printf("Connecting to %s...\n", ssid)
					wifiConnResp, connectErr := conn.AgentService.ConnectToWiFi(ctx, &agentpb.ConnectToWiFiRequest{
						Ssid:     ssid,
						Password: password,
					})
					if connectErr != nil {
						fmt.Printf("Failed to connect to WiFi: %v\n", connectErr)
					} else if !wifiConnResp.GetSuccess() {
						fmt.Printf("Failed to connect: %s\n", wifiConnResp.GetErrorMessage())
					} else {
						fmt.Printf("Connected to %s.\n", ssid)
					}
				}
			}

			// Step 3: Check agent version.
			fmt.Println()
			versionResp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
			if err != nil {
				fmt.Printf("Unable to check agent version: %v\n", err)
			} else {
				fmt.Printf("Agent version: %s\n", versionResp.GetVersion())
				if agentBehindCLI(version.Version, versionResp.GetVersion()) {
					fmt.Println("Agent is behind the CLI — consider running 'wendy device update'.")
				}
			}

			fmt.Println("\nSetup complete.")
			return nil
		},
	}
}

func newDeviceEnrollCmd() *cobra.Command {
	var name string
	var cloudGRPC string
	var orgID int32
	var acmeDirectoryURL string
	var offline bool
	var liteOptions liteEnrollmentOptions

	cmd := &cobra.Command{
		Use:         "enroll",
		Annotations: map[string]string{localEnrollmentAnnotation: "true"},
		Short:       "Enroll this device in Wendy Cloud",
		Long:        "Add the selected device to your organization using your saved sign-in. Run 'wendy cloud login' first. For Wendy Lite, connect over USB and keep it connected while the board reboots and completes enrollment.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("offline-proxy-port") && !offline {
				return fmt.Errorf("select USB enrollment with --offline to use a fixed proxy port")
			}
			ctx := cmd.Context()

			auth, err := resolveEnrollmentAuthEntry(cloudGRPC, orgID)
			if err != nil {
				return err
			}
			auth, err = prepareEnrollmentAuth(ctx, auth)
			if err != nil {
				return err
			}

			return runWithEnrollmentTarget(ctx, func() (*SelectedDevice, error) {
				pickerCtx := withDevicePickerPurpose(ctx, enrollmentPicker)
				return resolveTarget(pickerCtx, SuppressProvisioningHint(), SuppressPickerEnroll(), func(c *resolveConfig) {
					c.enrollmentTrustRecovery = true
				})
			}, func(target *SelectedDevice) error {
				return runSelectedDeviceEnrollment(cmd, target, auth, name, orgID, acmeDirectoryURL, liteOptions)
			})
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Device name")
	cmd.Flags().BoolVar(&offline, "offline", false, "Use this computer's internet connection over USB Ethernet without prompting for an enrollment connection")
	cmd.Flags().Uint16("offline-proxy-port", 0, "Fixed TCP port for USB enrollment (requires --offline, 0 picks a free port)")
	cmd.Flags().StringVar(&acmeDirectoryURL, "acme-directory-url", "", "ACME directory URL override for custom PKI deployments (OIDC accounts only)")
	cmd.Flags().Int32Var(&orgID, "org", 0, "Organization ID override for legacy enrollment; OIDC enrollment uses the session's tenant")
	cmd.Flags().StringVar(&cloudGRPC, "cloud-grpc", "", "Cloud API endpoint of the saved sign-in to use")
	cmd.Flags().StringVar(&liteOptions.brokerHost, "broker-host", "", "WendyCom broker TLS hostname (defaults to the Lite relay for the selected Cloud session)")
	cmd.Flags().Uint32Var(&liteOptions.brokerPort, "broker-port", 5055, "WendyCom broker TLS port for Wendy Lite")
	cmd.Flags().StringVar(&liteOptions.csrURL, "csr-url", "", "CSR enrollment base URL override for Wendy Lite on self-hosted PKI")
	cmd.Flags().StringVar(&liteOptions.timeURL, "time-url", "", "RFC 3161 signed-time endpoint for Wendy Lite (defaults to Sigstore)")
	cmd.Flags().StringVar(&liteOptions.caCertsURL, "ca-certs-url", "", "HTTPS CA-discovery URL for Wendy Lite (defaults to the selected PKI instance's EST endpoint)")
	cmd.Flags().StringVar(&liteOptions.estURL, "est-url", "", "HTTPS EST cacerts URL for Wendy Lite peer CA refresh and automatic discovery unless --ca-certs-url or explicit root bundles are supplied")
	cmd.Flags().StringVar(&liteOptions.deviceRoots, "device-roots", "", "Provision this device identity PEM CA bundle over USB (also requires --https-roots)")
	cmd.Flags().StringVar(&liteOptions.tsaRoots, "tsa-roots", "", "Signed-time PEM CA bundle (Sigstore's TSA root is bundled for the default endpoint)")
	cmd.Flags().StringVar(&liteOptions.httpsRoots, "https-roots", "", "Provision this HTTPS/broker PEM CA bundle over USB")
	return cmd
}

var confirmEnrollmentWifiFn = func() (bool, error) {
	return tui.ConfirmDefaultYes("Set up WiFi before enrolling?")
}

var pickEnrollmentWifiFn = pickWifiNetwork

// promptWifiIfNeeded offers WiFi setup when an adapter is disconnected.
// Status failures are optional; cancelling setup aborts enrollment.
func promptWifiIfNeeded(ctx context.Context, conn *grpcclient.AgentConnection) error {
	_, err := offerEnrollmentWifi(ctx, conn)
	return err
}

func offerEnrollmentWifi(ctx context.Context, conn *grpcclient.AgentConnection) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !isInteractiveTerminal() || !enrollmentWifiAvailable(ctx, conn) {
		return false, ctx.Err()
	}
	fmt.Println("No WiFi connection detected on the device.")
	accepted, err := confirmEnrollmentWifiFn()
	if err != nil {
		return false, enrollmentWifiError(err)
	}
	if !accepted {
		return false, nil
	}
	return true, configureEnrollmentWifi(ctx, conn)
}

func enrollmentWifiAvailable(ctx context.Context, conn *grpcclient.AgentConnection) bool {
	resp, err := conn.AgentService.GetWiFiStatus(ctx, &agentpb.GetWiFiStatusRequest{})
	return err == nil && resp != nil && resp.GetErrorMessage() == "" && !resp.GetConnected()
}

func configureEnrollmentWifi(ctx context.Context, conn *grpcclient.AgentConnection) error {
	target := &SelectedDevice{Agent: conn}
	ssid, err := pickEnrollmentWifiFn(ctx, target)
	if err != nil {
		return enrollmentWifiError(err)
	}

	password, err := promptWifiPassword(ssid)
	if err != nil {
		return enrollmentWifiError(err)
	}
	if selected, _ := ctx.Value(wifiCredentialTargetKey{}).(*SelectedDevice); selected != nil && password != "" {
		if err := confirmUnverifiedWiFiCredentials(selected); errors.Is(err, errUnverifiedWiFiDeclined) {
			// Declining Wi-Fi is not declining enrollment, as above.
			fmt.Println("WiFi credentials were not sent.")
			return nil
		} else if err != nil {
			return enrollmentWifiError(err)
		}
	}

	fmt.Printf("Connecting to %s...\n", ssid)
	wifiResp, err := conn.AgentService.ConnectToWiFi(ctx, &agentpb.ConnectToWiFiRequest{
		Ssid: ssid, Password: password,
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return enrollmentWifiError(err)
	} else if !wifiResp.GetSuccess() {
		fmt.Printf("WiFi connection failed: %s\n", wifiResp.GetErrorMessage())
	} else {
		fmt.Printf("Connected to %s.\n", ssid)
	}
	return nil
}

func enrollmentWifiError(err error) error {
	if errors.Is(err, ErrUserCancelled) || errors.Is(err, tui.ErrCancelled) {
		return ErrUserCancelled
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	fmt.Printf("WiFi setup failed: %v\n", err)
	return nil
}

// defaultEnrollmentName derives a device name from the connected host,
// stripping a .local suffix. Returns "" for bare IP addresses (no usable name).
// defaultEnrollmentName proposes the device's own advertised hostname. Cloud
// compares names without regard to case, so the suggestion is lowercased --
// but nothing else is repaired: a host that is not a DNS label is reported by
// validateHostnameArg rather than quietly mangled into one.
func defaultEnrollmentName(host string) string {
	h := strings.TrimSpace(host)
	if h == "" || net.ParseIP(h) != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(h, ".local"))
}

func enrollmentDeviceName(conn *grpcclient.AgentConnection, name string, taken func(string) bool, org string) (string, error) {
	return enrollmentName(conn.Host, name, taken, org)
}

// enrollmentName falls back to the device's own name for a blank one, unless
// another device in the organization holds it.
func enrollmentName(host, name string, taken func(string) bool, org string) (string, error) {
	if name == "" {
		defaultName := defaultEnrollmentName(host)
		if defaultName != "" && taken(defaultName) {
			if !isInteractiveTerminal() {
				return "", takenNameRefusal(defaultName, org, noTTYHintEnroll)
			}
			printTakenName(os.Stdout, defaultName, org)
			defaultName = suggestFreeName(defaultName, maxHostnameLen, taken)
		}
		if !isInteractiveTerminal() {
			if defaultName != "" {
				name = defaultName
			} else {
				return "", fmt.Errorf("device name is required; pass --name when not running interactively")
			}
		} else {
			prompt := "Device name"
			if defaultName != "" {
				prompt = fmt.Sprintf("Device name [%s]", defaultName)
			}
			fmt.Printf("%s: ", prompt)
			reader := bufio.NewReader(os.Stdin)
			line, _ := reader.ReadString('\n')
			name = strings.TrimSpace(line)
			if name == "" {
				name = defaultName
			}
			if name == "" {
				return "", fmt.Errorf("device name is required")
			}
		}
	}

	// The same rule 'wendy device rename' enforces, and the same one Cloud
	// applies to the asset row: a device whose hostname and Cloud row disagree
	// is one an operator cannot find by either name. Checking it here keeps a
	// bad name from reaching an enrollment that would refuse it anyway.
	if err := validateHostnameArg(name); err != nil {
		return "", fmt.Errorf("device name %q is not usable: %w", name, err)
	}

	return name, nil
}

func runEnrollDevice(ctx context.Context, conn *grpcclient.AgentConnection, auth *config.AuthConfig, name string, orgOverride int32, acmeDirectoryURLs ...string) error {
	identity, name, err := runEnrollDeviceIdentity(ctx, conn, auth, name, orgOverride, acmeDirectoryURLs...)
	if err != nil {
		return err
	}
	next, err := verifyAndSaveEnrollment(ctx, conn, auth, identity, name)
	if next != nil && next != conn {
		next.Close()
	}
	if network := enrollmentNetworkFrom(ctx); err == nil && network != nil && network.useUSB {
		if network.assetID != "" {
			fmt.Printf("Device enrolled over USB (name: %s, identity: %s, asset: %s).\n", name, identity.Principal, network.assetID)
		} else {
			fmt.Printf("Device enrolled over USB (identity: %s).\n", identity.Principal)
		}
	}
	return err
}

// requireClosedDeviceOwner is cloudenroll.RequireClosedDeviceOwner on this
// connection.
func requireClosedDeviceOwner(ctx context.Context, conn *grpcclient.AgentConnection) error {
	if conn == nil || conn.Conn == nil {
		return nil
	}
	return cloudenroll.RequireClosedDeviceOwner(ctx, conn.Conn)
}

func runEnrollDeviceIdentity(ctx context.Context, conn *grpcclient.AgentConnection, auth *config.AuthConfig, name string, orgOverride int32, acmeDirectoryURLs ...string) (*certs.WendyIdentity, string, error) {
	if auth == nil || len(auth.Certificates) == 0 {
		return nil, "", validateEnrollmentCertificate(auth)
	}
	acmeDirectoryURL := ""
	if len(acmeDirectoryURLs) > 0 {
		acmeDirectoryURL = acmeDirectoryURLs[0]
	}
	if network := enrollmentNetworkFrom(ctx); network != nil && network.useUSB && auth.OAuthIssuer == "" {
		return nil, "", fmt.Errorf("--offline requires a current Wendy Cloud sign-in")
	}
	if auth.OAuthIssuer == "" && acmeDirectoryURL != "" {
		return nil, "", fmt.Errorf("--acme-directory-url requires an OIDC login session")
	}
	if err := validateEnrollmentCertificate(auth); err != nil {
		return nil, "", err
	}
	if err := requireClosedDeviceOwner(ctx, conn); err != nil {
		return nil, "", err
	}
	// Only the new login flow uses direct PKI enrollment. Imported certificates
	// and legacy sessions retain the Cloud enrollment contract.
	if auth.OAuthIssuer != "" {
		return runOIDCEnrollDeviceIdentity(ctx, conn, auth, name, orgOverride, acmeDirectoryURL)
	}

	// Legacy sessions cannot list the organization's devices; Cloud's own check decides.
	name, err := enrollmentDeviceName(conn, name, func(string) bool { return false }, "")
	if err != nil {
		return nil, "", err
	}

	cert := auth.Certificates[0]

	cloudCreds, err := clouddefaults.CloudTransportCredentials(auth.CloudGRPC, &cert)
	if err != nil {
		return nil, "", err
	}
	dialOptions := append([]grpc.DialOption{grpc.WithTransportCredentials(cloudCreds)}, dpopDialOptions(auth)...)
	cloudConn, err := grpc.NewClient(auth.CloudGRPC, dialOptions...)
	if err != nil {
		return nil, "", fmt.Errorf("connecting to cloud: %w", err)
	}
	defer cloudConn.Close()

	tokenCtx, err := cloudContext(ctx, auth)
	if err != nil {
		return nil, "", err
	}

	// The selected session already identifies the enrollment organization.
	// Avoid requiring the organization-listing API just to enroll a device.
	orgID := int32(cert.OrganizationID)
	if orgOverride != 0 {
		orgID = orgOverride
	}

	certClient := cloudpb.NewCertificateServiceClient(cloudConn)
	tokenResp, err := certClient.CreateAssetEnrollmentToken(tokenCtx, &cloudpb.CreateAssetEnrollmentTokenRequest{
		OrganizationId: orgID,
		Name:           name,
		TtlSeconds:     600,
	})
	if status.Code(err) == codes.Unimplemented {
		return nil, "", fmt.Errorf("this Cloud deployment does not support legacy device enrollment; sign in with 'wendy auth login --email <your-email>' and retry: %w", err)
	}
	if err != nil {
		return nil, "", fmt.Errorf("creating enrollment token: %w", err)
	}

	fmt.Println("Enrolling device...")
	_, err = conn.ProvisioningService.StartProvisioning(ctx, &agentpb.StartProvisioningRequest{
		OrganizationId:  tokenResp.GetOrganizationId(),
		AssetId:         tokenResp.GetAssetId(),
		EnrollmentToken: tokenResp.GetEnrollmentToken(),
		CloudHost:       auth.CloudGRPC,
	})
	if err != nil {
		return nil, "", fmt.Errorf("enrolling device: %w", err)
	}

	fmt.Printf("Device enrolled (org: %s, asset: %d).\n",
		orgLabel(auth.CloudGRPC, tokenResp.GetOrganizationId()), tokenResp.GetAssetId())
	return &certs.WendyIdentity{OrgID: tokenResp.GetOrganizationId(), EntityType: certs.EntityAsset, EntityID: strconv.FormatInt(int64(tokenResp.GetAssetId()), 10)}, name, nil
}

func pickAuthEntry(cloudGRPC string) (*config.AuthConfig, error) {
	auth, err := resolveAuthEntry(cloudGRPC)
	if err != nil {
		return nil, err
	}
	// Keep pre-expiry renewal first; OIDC operators can then re-issue through
	// their current sign-in session. This picker has no caller context, so
	// both network paths impose their own timeout.
	var before string
	if len(auth.Certificates) > 0 {
		before = auth.Certificates[0].PemCertificate
	}
	if auth.OAuthIssuer != "" && auth.ServiceAccount == "" {
		if err := prepareDefaultCloudCertificate(context.Background(), auth); err != nil {
			return nil, err
		}
	} else if rerr := ensureFreshCertificateFn(context.Background(), auth); rerr != nil {
		reportStaleCertificate(rerr)
	}
	// A renewal is a certificate refresh: retry an unbound registry key, as
	// 'wendy auth refresh-certs' does. Here, not in the pre-flight itself,
	// whose other callers hold the auth refresh lock this needs.
	if auth.OAuthIssuer != "" && len(auth.Certificates) > 0 && auth.Certificates[0].PemCertificate != before {
		retryRegistryKey(auth)
	}
	return auth, nil
}

// resolveAuthEntry selects a session without renewing or warning, so enrollment
// can handle expired credentials before connecting to a device or prompting.
func resolveAuthEntry(cloudGRPC string) (*config.AuthConfig, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	// A current context that points at a removed session is treated as unset;
	// warn so the user understands why the picker appeared instead of auto-selecting.
	if cloudGRPC == "" && cfg.CurrentContext != "" {
		if _, ok := cfg.ContextByName(cfg.CurrentContext); !ok {
			fmt.Fprintf(os.Stderr, "warning: current context %q no longer exists; clear it with 'wendy auth default --clear'\n", cfg.CurrentContext)
		}
	}
	var pick config.SessionPicker
	if isInteractiveTerminal() {
		pick = pickAuthSessionFn
	}
	return config.ResolveAuth(cfg, cloudGRPC, pick)
}

// reportStaleCertificate prints why the stored certificate could not be renewed
// and what to do about it. It does not fail the command: the connection attempt
// is still worth making — the certificate may be accepted anyway, and a
// connection error carries better context than a guess made here.
func reportStaleCertificate(err error) {
	if jsonOutput {
		plainNotice("warning: %s. Sign in again to get a new one: wendy auth login", err.Error())
		return
	}
	fmt.Fprintln(os.Stderr, staleCertificateWarning(err))
}

// staleCertificateWarning is the styled warning and remedy, also shown inside
// views that own the terminal.
func staleCertificateWarning(err error) string {
	return tui.WarningMessage(capitalizeFirst(err.Error())+".") + "\n  Sign in again to get a new one: wendy auth login"
}

// capitalizeFirst upper-cases the first rune so an error string reads as a
// sentence when printed as one.
func capitalizeFirst(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	return string(unicode.ToUpper(r[0])) + string(r[1:])
}

func newDeviceUnenrollCmd() *cobra.Command {
	var assumeYes bool
	var cloudGRPC string
	var uuidAssetID string
	var checkOnly bool
	var cloudOnly bool
	var force bool

	cmd := &cobra.Command{
		Use:   "unenroll",
		Args:  cobra.NoArgs,
		Short: "Unenroll a device and remove it from Wendy Cloud",
		Long: "Reverses 'wendy device enroll'. For a UUID/direct PKI device reached over direct LAN mTLS, Cloud revokes " +
			"its certificate and deletes the asset, then the device verifies Cloud's signed reset authorization and erases its credentials; " +
			"it can then enroll again. Agents without Cloud-authenticated reset support are refused before any change. " +
			"If Cloud has no record of such a device, --force clears only its local enrollment over that connection; this needs Agent local-reset support, " +
			"refuses a device Cloud still lists, and does not revoke certificates or delete Cloud records. " +
			"Numeric legacy enrollment retains its separate cleanup path. " +
			"For Wendy Lite over USB, removes the cloud enrollment, clears the board's identity and reboots it while preserving Wi-Fi and apps. Requires firmware with enrollment reset support. " +
			"Use --cloud-only or 'wendy cloud device unenroll' to remove an offline device by asset ID or name without contacting it.",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			runCloud := func(selector string) error {
				if uuidAssetID != "" || checkOnly || force {
					return fmt.Errorf("--asset-id, --check and --force require a directly connected WendyOS device with v2 UUID enrollment")
				}
				return runCloudDeviceUnenroll(cmd, cloudGRPC, selector, "", assumeYes)
			}

			selector, cloudMode, err := cloudUnenrollTarget(cmd, cloudOnly)
			if err != nil {
				return err
			}
			if cloudMode {
				return runCloud(selector)
			}
			target, err := resolveUnenrollTargetFn(ctx, SuppressProvisioningHint(), SuppressPickerEnroll(), SuppressUpdateCheck(), DisableSessionBroker())
			if err != nil {
				if completionErr := recoverCompletedV2Unenroll(ctx, cloudGRPC, uuidAssetID); completionErr == nil {
					return nil
				} else {
					return fmt.Errorf("%w; prior-reset reconciliation: %v", err, completionErr)
				}
			}
			defer target.Close()
			if _, scoped, parseErr := parseCloudDeviceSelector(target.Selector); scoped {
				if parseErr != nil {
					return parseErr
				}
				return runCloud(target.Selector)
			}
			if isLiteTarget(target) {
				if uuidAssetID != "" || checkOnly || force {
					return fmt.Errorf("--asset-id, --check and --force require a directly connected WendyOS device with v2 UUID enrollment")
				}
				if target.External.ConnectionType() == "Cloud" {
					selector := target.Selector
					if selector == "" {
						info := target.External.ConnectionInfo
						selector = (cloudDeviceSelector{Endpoint: info["cloud"], TenantUUID: info["tenantId"], AssetUUID: info["assetId"]}).String()
					}
					return runCloud(selector)
				}
				return runLiteDeviceUnenroll(cmd, *target.External, cloudGRPC, assumeYes)
			}
			conn, err := connectFromSelectedDevice(target, resolveConfig{suppressProvisioningHint: true})
			if err != nil {
				if completionErr := recoverCompletedV2Unenroll(ctx, cloudGRPC, uuidAssetID); completionErr == nil {
					return nil
				} else {
					return fmt.Errorf("%w; prior-reset reconciliation: %v", err, completionErr)
				}
			}

			// Determine the device's current enrollment so we know which cloud
			// asset to clean up afterwards. The peer is the certificate a numeric
			// legacy reset forgets the pins of.
			var provPeer grpcpeer.Peer
			provResp, err := conn.ProvisioningService.IsProvisioned(ctx, &agentpb.IsProvisionedRequest{}, grpc.Peer(&provPeer))
			if err != nil {
				return fmt.Errorf("checking provisioning status: %w", err)
			}
			prov := provResp.GetProvisioned()
			if prov == nil {
				v2State, readErr := agentpbv2.NewWendyProvisioningServiceClient(conn.Conn).IsProvisioned(ctx, &agentpbv2.IsProvisionedRequest{})
				if readErr == nil && len(v2State.GetNotProvisioned().GetUnenrollmentCompletion()) != 0 {
					return reconcileCompletedV2Unenroll(ctx, v2State.GetNotProvisioned().GetUnenrollmentCompletion(), cloudGRPC, uuidAssetID)
				}
				return fmt.Errorf("device is not provisioned; no authenticated unenrollment completion evidence")
			}
			cloudHost := prov.GetCloudHost()
			orgID := prov.GetOrganizationId()
			assetID := prov.GetAssetId()

			// Numeric Cloud v1 keeps its original RPC path and caller context;
			// it must not depend on a v2 Agent endpoint or the new timeout.
			if !isLegacyCloudEnrollment(orgID, assetID) {
				v2Ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
				defer cancel()
				var verifiedPeer grpcpeer.Peer
				v2State, v2Err := agentpbv2.NewWendyProvisioningServiceClient(conn.Conn).IsProvisioned(v2Ctx, &agentpbv2.IsProvisionedRequest{}, grpc.Peer(&verifiedPeer))
				if v2Err == nil && v2State.GetProvisioned().GetPrincipalUri() != "" {
					return runV2DeviceUnenroll(v2Ctx, conn, v2State.GetProvisioned(), &verifiedPeer, cloudGRPC, uuidAssetID, assumeYes, checkOnly, force)
				}
				return fmt.Errorf("cannot safely identify this enrollment; refusing numeric legacy cleanup; update the Agent for v2 unenrollment")
			}
			if uuidAssetID != "" || checkOnly || force {
				return fmt.Errorf("--asset-id, --check and --force are for v2 UUID enrollments only")
			}

			if !assumeYes {
				if !isInteractiveTerminal() {
					return fmt.Errorf("unenroll is destructive; pass --yes to confirm when not running interactively")
				}
				fmt.Printf("This will unenroll the device (org: %s, asset: %d) and delete its asset in Wendy Cloud.\n", orgLabel(cloudHost, orgID), assetID)
				if !confirmDefaultNoFn("Continue?") {
					fmt.Println("Aborted.")
					return nil
				}
			}

			cloudConn, cloudCtx, cloudAuth, err := dialLegacyUnenrollCloudFn(ctx, cloudGRPC, cloudHost)
			if err != nil {
				return fmt.Errorf("cloud cleanup preflight failed; device was not reset: %w", err)
			}
			defer cloudConn.Close()

			result, cloudErr := performLegacyDeviceUnenroll(cloudCtx, cloudConn, orgID, assetID, cloudAuth.Certificates[0].UserID, func() error {
				_, err := conn.ProvisioningService.Unprovision(ctx, &agentpb.UnprovisionRequest{})
				return err
			})
			if !result.DeviceReset {
				return cloudErr
			}
			// The reset erased the device's enrolled identity whether or not
			// Cloud cleanup then succeeded, so forget it now: a pin left behind
			// refuses every later connection to the unprovisioned device
			// (WDY-3974). The Cloud retry below never contacts the device.
			identityKeys := legacyResetIdentityKeys(conn, &provPeer, orgID, assetID)
			pinErr := forgetResetDeviceIdentity(identityKeys...)
			if pinErr != nil {
				pinErr = fmt.Errorf("device reset, but clearing this CLI's saved identity for it failed: %w; run %s", pinErr, unpinCommandsFor(identityKeys))
			}
			retrySelector := (cloudDeviceSelector{Endpoint: cloudConn.Target(), OrgID: orgID, AssetID: assetID}).String()
			retryCommand := "wendy cloud device unenroll --device " + shellQuoteArg(retrySelector)

			if jsonOutput {
				out := map[string]any{
					"deviceReset":    result.DeviceReset,
					"certsRevoked":   result.CertificatesRevoked,
					"assetDeleted":   result.AssetDeleted,
					"organizationId": orgID,
					"assetId":        assetID,
					"cloud":          cloudConn.Target(),
				}
				if cloudErr != nil {
					out["cloudError"] = cloudErr.Error()
					out["retryCommand"] = retryCommand
				}
				if pinErr != nil {
					out["pinError"] = pinErr.Error()
				}
				data, marshalErr := json.MarshalIndent(out, "", "  ")
				if marshalErr != nil {
					return marshalErr
				}
				fmt.Println(string(data))
			} else {
				fmt.Println("Device reset to unprovisioned state.")
				if cloudErr != nil {
					fmt.Printf("Cloud cleanup is incomplete for org %d, asset %d in %s.\n", orgID, assetID, cloudConn.Target())
					fmt.Printf("Retry cloud cleanup: %s\n", retryCommand)
					fmt.Printf("If the legacy Cloud API remains unavailable, remove asset %d from organization %d in that Cloud dashboard.\n", assetID, orgID)
					// The pins just cleared come back while the asset is listed:
					// Cloud's roster is authority for seedPinsFromCloudAssets, and
					// the Cloud-only retry deliberately keeps pins.
					fmt.Printf("Until then, commands that read Cloud's device list, such as 'wendy cloud discover', pin this device again; if a later connection is refused, run 'wendy device unpin %s'.\n", shellQuoteArg(certs.AssetURN(orgID, assetID)))
				} else {
					fmt.Printf("Revoked %d certificate(s) and deleted asset %d from Wendy Cloud.\n", result.CertificatesRevoked, assetID)
				}
			}

			if pinErr != nil {
				return errors.Join(cloudErr, pinErr)
			}
			return cloudErr
		},
	}

	cmd.Flags().BoolVar(&assumeYes, "yes", false, "Skip the confirmation prompt")
	cmd.Flags().StringVar(&uuidAssetID, "asset-id", "", "Exact Cloud asset UUID to unenroll or reconcile (v2 UUID enrollments only); must match the device's Cloud binding")
	cmd.Flags().BoolVar(&checkOnly, "check", false, "Only verify the Cloud binding and the Agent's authenticated-reset support, or with --force its local-reset support; change nothing (v2 UUID enrollments only)")
	cmd.Flags().BoolVar(&cloudOnly, "cloud-only", false, "Remove the cloud enrollment without contacting or resetting the device; --device accepts an asset ID, name, or PKI device ID")
	cmd.Flags().StringVar(&cloudGRPC, "cloud-grpc", "", "Cloud gRPC endpoint for cleanup (cloud-only uses the selected auth session; local WendyOS uses its enrolled cloud host)")
	cmd.Flags().BoolVar(&force, "force", false, "Clear only the local enrollment of a device Cloud has no record of; does not revoke its certificate or delete a Cloud record (v2 UUID enrollments over direct LAN only)")
	cmd.MarkFlagsMutuallyExclusive("force", "asset-id")
	cmd.MarkFlagsMutuallyExclusive("force", "cloud-only")
	return cmd
}

// dialCloud opens an authenticated gRPC connection to Wendy Cloud using the
// user's stored session for target (or deviceCloudHost when target is empty).
// It returns the connection, a context carrying the auth token, and the selected
// session. The caller must Close the connection.
func dialCloud(ctx context.Context, target, deviceCloudHost string) (*grpc.ClientConn, context.Context, *config.AuthConfig, error) {
	if target == "" {
		target = deviceCloudHost
	}
	auth, err := pickAuthEntry(target)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("selecting cloud auth session: %w", err)
	}
	if len(auth.Certificates) == 0 {
		return nil, nil, nil, fmt.Errorf("auth session has no certificates; re-run 'wendy auth login'")
	}
	cert := auth.Certificates[0]

	creds, credsErr := clouddefaults.CloudTransportCredentials(auth.CloudGRPC, &cert)
	if credsErr != nil {
		return nil, nil, nil, credsErr
	}

	dialOptions := append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, dpopDialOptions(auth)...)
	cloudConn, dialErr := grpc.NewClient(auth.CloudGRPC, dialOptions...)
	if dialErr != nil {
		return nil, nil, nil, fmt.Errorf("connecting to cloud: %w", dialErr)
	}
	cloudCtx, ctxErr := cloudContext(ctx, auth)
	if ctxErr != nil {
		cloudConn.Close()
		return nil, nil, nil, ctxErr
	}
	return cloudConn, cloudCtx, auth, nil
}

// scanWiFiNetworks queries the agent for available WiFi networks.
func scanWiFiNetworks(ctx context.Context, conn *grpcclient.AgentConnection) ([]*agentpb.ListWiFiNetworksResponse_WiFiNetwork, error) {
	resp, err := conn.AgentService.ListWiFiNetworks(ctx, &agentpb.ListWiFiNetworksRequest{})
	if err != nil {
		return nil, fmt.Errorf("listing WiFi networks: %w", err)
	}
	return resp.GetNetworks(), nil
}

// parseSeverityLevel converts a severity name (e.g. "trace", "info") to its
// OpenTelemetry severity number. Returns 0 if the name is not recognized.
func parseSeverityLevel(name string) int32 {
	switch strings.ToLower(name) {
	case "trace":
		return int32(logspb.SeverityNumber_SEVERITY_NUMBER_TRACE)
	case "debug":
		return int32(logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG)
	case "info":
		return int32(logspb.SeverityNumber_SEVERITY_NUMBER_INFO)
	case "warn", "warning":
		return int32(logspb.SeverityNumber_SEVERITY_NUMBER_WARN)
	case "error":
		return int32(logspb.SeverityNumber_SEVERITY_NUMBER_ERROR)
	case "fatal":
		return int32(logspb.SeverityNumber_SEVERITY_NUMBER_FATAL)
	default:
		return 0
	}
}

// formatKernelLogRecord renders a kernel record in classic dmesg style:
// "[ seconds.microseconds] message", with seconds right-aligned to 5 columns
// and microseconds zero-padded to 6 digits.
func formatKernelLogRecord(rec *agentpb.KernelLogRecord) string {
	ts := rec.GetTimestampUs()
	sec := ts / 1_000_000
	usec := ts % 1_000_000
	return fmt.Sprintf("[%5d.%06d] %s", sec, usec, rec.GetMessage())
}

func newDeviceLogsCmd() *cobra.Command {
	var appName string
	var readOnly bool
	var serviceName string
	var minSeverity int32
	var level string
	var tail int32
	var noFollow bool

	cmd := &cobra.Command{
		Use:   "logs [app]",
		Short: "Stream WendyOS logs or the Wendy Lite firmware console",
		Long: "Stream logs from containers on WendyOS or the firmware console on Wendy Lite.\n\n" +
			"Wendy Lite streams buffered and live console output over USB, LAN, or BLE.\n" +
			"App/service/severity filters, --tail, and --no-follow apply to WendyOS only.\n\n" +
			"Pass an app name (positionally or with --app) to see only that app's\n" +
			"logs. Without a filter, logs from every container and the agent itself\n" +
			"are streamed, which can include agent lifecycle messages.\n\n" +
			"Pass --no-follow (usually with --tail N) to print the recent logs the\n" +
			"device replays and exit instead of following new output.\n\n" +
			"To inspect the device kernel ring buffer (dmesg), use `wendy device os-logs`.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			// Accept the app name positionally (e.g. `wendy device logs IronPaws`)
			// as well as via --app. Without this the positional argument was
			// silently ignored, so the command streamed every container's logs
			// instead of the requested app's (see issue #1169).
			if len(args) == 1 {
				if appName != "" && appName != args[0] {
					return fmt.Errorf("conflicting app names: %q (positional) and %q (--app)", args[0], appName)
				}
				appName = args[0]
			}

			target, err := resolveTarget(ctx, append(monitoringOptions(readOnly), SuppressPickerEnroll())...)
			if err != nil {
				if errors.Is(ctx.Err(), context.Canceled) {
					return nil
				}
				return err
			}
			if isLiteTarget(target) {
				return runLiteDeviceLogs(cmd, target, appName)
			}
			cfg := resolveConfig{}
			for _, option := range monitoringOptions(readOnly) {
				option(&cfg)
			}
			conn, err := connectFromSelectedDevice(target, cfg)
			if err != nil {
				return err
			}
			defer conn.Close()

			// --level takes precedence over --min-severity when both are set.
			if level != "" {
				if sev := parseSeverityLevel(level); sev > 0 {
					minSeverity = sev
				} else {
					return fmt.Errorf("unknown log level %q (use trace, debug, info, warn, error, or fatal)", level)
				}
			}

			req := &agentpb.StreamLogsRequest{NoFollow: noFollow}
			if appName != "" {
				req.AppName = &appName
			}
			if serviceName != "" {
				req.ServiceName = &serviceName
			}
			// Default to INFO so dmesg debug/trace output is hidden unless the
			// user explicitly requests a lower level.
			if !cmd.Flags().Changed("level") && !cmd.Flags().Changed("min-severity") {
				infoSev := parseSeverityLevel("info")
				req.MinSeverity = &infoSev
			} else if minSeverity > 0 {
				req.MinSeverity = &minSeverity
			}
			if tail > 0 {
				req.LastN = &tail
			}

			// Tell the user which logs are requested and that waiting is expected.
			// Without this the command appears to hang after connecting, with
			// no way to tell streaming from a stuck command (see issue #1169).
			// Printed to stderr (via cliLogln) so it never mixes into piped or
			// --json log output.
			if !jsonOutput {
				target := "the device"
				switch {
				case appName != "":
					target = appName
				case serviceName != "":
					target = serviceName
				}
				if noFollow && tail > 0 {
					cliLogln("Requesting up to %d recent log batches from %s.", tail, target)
				} else if noFollow {
					cliLogln("Requesting recent logs from %s.", target)
				} else if tail > 0 {
					cliLogln("Opening logs from %s: up to %d recent batches, then live. Press Ctrl-C to stop.", target, tail)
				} else {
					cliLogln("Opening logs from %s. Waiting for new logs; press Ctrl-C to stop.", target)
				}
			}

			liveSeparatorPrinted := tail == 0 || noFollow
			seenHistory := false

			res, err := consumeLogStreamWithRetry(ctx, func(streamCtx context.Context) (logStreamReceiver, error) {
				return conn.TelemetryService.StreamLogs(streamCtx, req)
			}, !noFollow, func(resp *agentpb.StreamLogsResponse) {
				logs := resp.GetLogs()
				if logs == nil {
					return
				}

				// Track whether any history was received.
				if resp.IsHistory {
					seenHistory = true
				}

				// Print separator only when transitioning from actual history to live.
				if !liveSeparatorPrinted && seenHistory && !resp.IsHistory {
					liveSeparatorPrinted = true
					if !jsonOutput {
						fmt.Println(logMetaStyle.Render("── live ──────────────────────"))
					}
				}

				for _, rl := range logs.GetResourceLogs() {
					svcName := resourceServiceName(rl.GetResource())
					for _, sl := range rl.GetScopeLogs() {
						for _, lr := range sl.GetLogRecords() {
							if jsonOutput {
								printLogRecordJSON(svcName, lr)
							} else {
								printLogRecord(svcName, lr)
							}
						}
					}
				}
			}, func(message string) { cliLogln("%s", message) }, []time.Duration{time.Second, 2 * time.Second})
			if err != nil {
				return err
			}
			if noFollow {
				// On stderr in every mode: stdout stays pure log lines.
				if hint := noFollowHint(res, tail); hint != "" {
					cliLogln("%s", hint)
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&appName, "app", "", "Filter by application name")
	cmd.Flags().StringVar(&serviceName, "service", "", "Filter by service name")
	cmd.Flags().Int32Var(&minSeverity, "min-severity", 0, "Minimum log severity number")
	cmd.Flags().StringVar(&level, "level", "", "Minimum log level (trace, debug, info, warn, error, fatal)")
	cmd.Flags().Int32Var(&tail, "tail", 0, "Request the last N stored log batches matching the filters (default 0); continue live unless --no-follow")
	cmd.Flags().BoolVar(&noFollow, "no-follow", false, "Print the logs the device replays (see --tail) and exit instead of following new output; device agents released before 2026-08-19 replay history only with --tail")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "Observe an existing device without starting VMs or managing updates")

	return cmd
}

// newDeviceOSLogsCmd dumps the device kernel ring buffer (dmesg). It is a sibling
// of `device logs` (container/agent logs): the kernel buffer is a different data
// flow — raw, unredacted, and not filterable by app/service — so it lives in its
// own command rather than as a flag on `logs`.
func newDeviceOSLogsCmd() *cobra.Command {
	var follow bool

	cmd := &cobra.Command{
		Use: "os-logs",
		// Hidden: a low-level kernel diagnostic for operators who know to reach
		// for it, kept out of the main `device` listing to avoid cluttering the
		// everyday command surface. It still works and is documented.
		Hidden: true,
		Short:  "Dump the device kernel ring buffer (dmesg)",
		Long: "Dump the device's kernel ring buffer (dmesg) for inspecting kernel,\n" +
			"boot, and hardware messages.\n\n" +
			"By default it replays the buffered records and then keeps following new\n" +
			"ones until you interrupt with ctrl-c (like `dmesg -w`). Pass --follow=false\n" +
			"(-f=false) for a one-shot snapshot that prints the current buffer and exits\n" +
			"(like `dmesg`).\n\n" +
			"Output is raw and unredacted. Each record is printed in classic dmesg style,\n" +
			"`[ seconds.microseconds] message`; with --json each record is emitted as one\n" +
			"JSON object (timestamp_us, level, message). Available on Linux devices only.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runKernelLogDump(cmd.Context(), follow)
		},
	}

	cmd.Flags().BoolVarP(&follow, "follow", "f", true, "Keep following new kernel records after replaying the buffer; use --follow=false for a one-shot dump")

	return cmd
}

// runKernelLogDump fetches the device kernel ring buffer via DumpKernelLog and
// prints it in classic dmesg style (or as one JSON object per record when
// --json is set). With follow=true it keeps streaming new records until the
// user interrupts (ctrl-c); with follow=false it returns once the buffer drains.
func runKernelLogDump(ctx context.Context, follow bool) error {
	// Interrupt cancels the stream so follow mode exits cleanly on ctrl-c.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	conn, err := connectToAgent(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	stream, err := conn.AgentService.DumpKernelLog(ctx, &agentpb.DumpKernelLogRequest{Follow: &follow})
	if err != nil {
		return fmt.Errorf("requesting kernel log: %w", err)
	}

	for {
		resp, err := stream.Recv()
		// io.EOF ends a one-shot dump; a cancelled context ends a follow stream
		// on ctrl-c. Both are clean exits.
		if err == io.EOF || ctx.Err() != nil {
			break
		}
		if err != nil {
			return fmt.Errorf("receiving kernel log: %w", err)
		}
		for _, rec := range resp.GetRecords() {
			if jsonOutput {
				data, _ := json.Marshal(map[string]any{
					"timestamp_us": rec.GetTimestampUs(),
					"level":        rec.GetLevel(),
					"message":      rec.GetMessage(),
				})
				fmt.Println(string(data))
			} else {
				fmt.Println(formatKernelLogRecord(rec))
			}
		}
	}

	return nil
}

var (
	logTraceStyle = lipgloss.NewStyle().Foreground(tui.ColorDim)
	logDebugStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	logInfoStyle  = lipgloss.NewStyle().Foreground(tui.Emerald400)
	logWarnStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	logErrorStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	logFatalStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("196")).Bold(true)
	logTimeStyle  = lipgloss.NewStyle().Foreground(tui.ColorDim)
	logAppStyle   = lipgloss.NewStyle().Foreground(tui.Emerald300)
	logMetaStyle  = lipgloss.NewStyle().Foreground(tui.ColorDim)
)

func severityLabel(sev logspb.SeverityNumber) (string, lipgloss.Style) {
	switch {
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_FATAL:
		return "FATAL", logFatalStyle
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_ERROR:
		return "ERROR", logErrorStyle
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_WARN:
		return "WARN ", logWarnStyle
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_INFO:
		return "INFO ", logInfoStyle
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG:
		return "DEBUG", logDebugStyle
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_TRACE:
		return "TRACE", logTraceStyle
	default:
		return "     ", logInfoStyle
	}
}

func resourceServiceName(res *resourcepb.Resource) string {
	if res == nil {
		return ""
	}
	for _, attr := range res.GetAttributes() {
		if attr.GetKey() == "service.name" {
			return attr.GetValue().GetStringValue()
		}
	}
	return ""
}

func anyValueString(v *commonpb.AnyValue) string {
	if v == nil {
		return ""
	}
	switch v.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return v.GetStringValue()
	case *commonpb.AnyValue_IntValue:
		return fmt.Sprintf("%d", v.GetIntValue())
	case *commonpb.AnyValue_DoubleValue:
		return fmt.Sprintf("%g", v.GetDoubleValue())
	case *commonpb.AnyValue_BoolValue:
		return fmt.Sprintf("%t", v.GetBoolValue())
	default:
		return fmt.Sprintf("%v", v)
	}
}

func printLogRecordJSON(service string, lr *logspb.LogRecord) {
	entry := map[string]any{
		"timestamp": time.Unix(0, int64(lr.GetTimeUnixNano())).UTC().Format(time.RFC3339Nano),
		"severity":  lr.GetSeverityText(),
	}
	if service != "" {
		entry["service"] = service
	}
	if body := lr.GetBody(); body != nil {
		entry["body"] = body.GetStringValue()
	}
	if attrs := lr.GetAttributes(); len(attrs) > 0 {
		meta := make(map[string]string, len(attrs))
		for _, kv := range attrs {
			meta[kv.GetKey()] = anyValueString(kv.GetValue())
		}
		entry["attributes"] = meta
	}
	data, _ := json.Marshal(entry)
	fmt.Println(string(data))
}

func printLogRecord(service string, lr *logspb.LogRecord) {
	writeLogRecord(os.Stdout, service, lr)
}

func writeLogRecord(w io.Writer, service string, lr *logspb.LogRecord) {
	ts := time.Unix(0, int64(lr.GetTimeUnixNano())).Local().Format("15:04:05.000")
	label, style := severityLabel(lr.GetSeverityNumber())

	var b strings.Builder
	b.WriteString(logTimeStyle.Render(ts))
	b.WriteByte(' ')
	b.WriteString(style.Render(label))
	if service != "" {
		b.WriteByte(' ')
		b.WriteString(logAppStyle.Render("[" + service + "]"))
	}

	body := lr.GetBody()
	if body != nil {
		b.WriteByte(' ')
		b.WriteString(body.GetStringValue())
	}

	attrs := lr.GetAttributes()
	if len(attrs) > 0 {
		b.WriteByte(' ')
		for i, kv := range attrs {
			if i > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(logMetaStyle.Render(kv.GetKey() + "=" + anyValueString(kv.GetValue())))
		}
	}

	fmt.Fprintln(w, b.String())
}

func newDeviceTelemetryStreamCmd() *cobra.Command {
	var appName string
	var serviceName string
	var enableLogs bool
	var enableMetrics bool
	var enableTraces bool

	cmd := &cobra.Command{
		Use:    "telemetry-stream",
		Short:  "Stream telemetry data (logs, metrics, traces) as JSONL",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// If no flags were explicitly set, enable all streams.
			if !cmd.Flags().Changed("logs") && !cmd.Flags().Changed("metrics") && !cmd.Flags().Changed("traces") {
				enableLogs = true
				enableMetrics = true
				enableTraces = true
			}

			ctx := cmd.Context()
			conn, err := connectToAgent(ctx)
			if err != nil {
				return err
			}
			defer conn.Close()

			enc := json.NewEncoder(os.Stdout)

			var mu sync.Mutex
			emit := func(v any) {
				mu.Lock()
				defer mu.Unlock()
				enc.Encode(v) //nolint:errcheck
			}

			var wg sync.WaitGroup
			errc := make(chan error, 3)

			if enableLogs {
				wg.Add(1)
				go func() {
					defer wg.Done()
					logReq := &agentpb.StreamLogsRequest{}
					if appName != "" {
						logReq.AppName = &appName
					}
					if serviceName != "" {
						logReq.ServiceName = &serviceName
					}
					stream, err := conn.TelemetryService.StreamLogs(ctx, logReq)
					if err != nil {
						errc <- fmt.Errorf("starting log stream: %w", err)
						return
					}
					for {
						resp, err := stream.Recv()
						if err == io.EOF {
							return
						}
						if err != nil {
							errc <- fmt.Errorf("receiving logs: %w", err)
							return
						}
						logs := resp.GetLogs()
						if logs == nil {
							continue
						}
						for _, rl := range logs.GetResourceLogs() {
							res := kvMapFromResource(rl.GetResource())
							svc := res["service.name"]
							for _, sl := range rl.GetScopeLogs() {
								for _, lr := range sl.GetLogRecords() {
									sev, sevNum := severityTextAndNumber(lr.GetSeverityNumber())
									emit(telemetryLogEntry{
										Type:           "log",
										Timestamp:      formatNanoUTC(lr.GetTimeUnixNano()),
										TimestampNano:  lr.GetTimeUnixNano(),
										Severity:       sev,
										SeverityNumber: sevNum,
										Service:        svc,
										Resource:       res,
										Body:           anyValueString(lr.GetBody()),
										Attributes:     kvMapFromKeyValues(lr.GetAttributes()),
									})
								}
							}
						}
					}
				}()
			}

			if enableMetrics {
				wg.Add(1)
				go func() {
					defer wg.Done()
					metricReq := &agentpb.StreamMetricsRequest{}
					if appName != "" {
						metricReq.AppName = &appName
					}
					if serviceName != "" {
						metricReq.ServiceName = &serviceName
					}
					stream, err := conn.TelemetryService.StreamMetrics(ctx, metricReq)
					if err != nil {
						errc <- fmt.Errorf("starting metrics stream: %w", err)
						return
					}
					for {
						resp, err := stream.Recv()
						if err == io.EOF {
							return
						}
						if err != nil {
							errc <- fmt.Errorf("receiving metrics: %w", err)
							return
						}
						metrics := resp.GetMetrics()
						if metrics == nil {
							continue
						}
						for _, rm := range metrics.GetResourceMetrics() {
							res := kvMapFromResource(rm.GetResource())
							svc := res["service.name"]
							for _, sm := range rm.GetScopeMetrics() {
								for _, m := range sm.GetMetrics() {
									emitMetricDataPoints(emit, m, svc, res)
								}
							}
						}
					}
				}()
			}

			if enableTraces {
				wg.Add(1)
				go func() {
					defer wg.Done()
					traceReq := &agentpb.StreamTracesRequest{}
					if appName != "" {
						traceReq.AppName = &appName
					}
					if serviceName != "" {
						traceReq.ServiceName = &serviceName
					}
					stream, err := conn.TelemetryService.StreamTraces(ctx, traceReq)
					if err != nil {
						errc <- fmt.Errorf("starting traces stream: %w", err)
						return
					}
					for {
						resp, err := stream.Recv()
						if err == io.EOF {
							return
						}
						if err != nil {
							errc <- fmt.Errorf("receiving traces: %w", err)
							return
						}
						traces := resp.GetTraces()
						if traces == nil {
							continue
						}
						for _, rs := range traces.GetResourceSpans() {
							res := kvMapFromResource(rs.GetResource())
							svc := res["service.name"]
							for _, ss := range rs.GetScopeSpans() {
								for _, span := range ss.GetSpans() {
									startNano := span.GetStartTimeUnixNano()
									endNano := span.GetEndTimeUnixNano()
									durationMs := float64(endNano-startNano) / 1e6

									status := telemetryTraceStatus{Code: "UNSET"}
									if s := span.GetStatus(); s != nil {
										status.Code = s.GetCode().String()
										status.Message = s.GetMessage()
									}

									emit(telemetryTraceEntry{
										Type:          "span",
										TraceID:       hex.EncodeToString(span.GetTraceId()),
										SpanID:        hex.EncodeToString(span.GetSpanId()),
										ParentSpanID:  hex.EncodeToString(span.GetParentSpanId()),
										Name:          span.GetName(),
										Kind:          span.GetKind().String(),
										StartTime:     formatNanoUTC(startNano),
										EndTime:       formatNanoUTC(endNano),
										StartTimeNano: startNano,
										EndTimeNano:   endNano,
										DurationMs:    durationMs,
										Status:        status,
										Service:       svc,
										Attributes:    kvMapFromKeyValues(span.GetAttributes()),
										Resource:      res,
									})
								}
							}
						}
					}
				}()
			}

			// Wait for all goroutines, return first error if any.
			go func() {
				wg.Wait()
				close(errc)
			}()

			for err := range errc {
				if err != nil && ctx.Err() == nil {
					return err
				}
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&appName, "app", "", "Filter by application name")
	cmd.Flags().StringVar(&serviceName, "service", "", "Filter by service name")
	cmd.Flags().BoolVar(&enableLogs, "logs", false, "Include logs")
	cmd.Flags().BoolVar(&enableMetrics, "metrics", false, "Include metrics")
	cmd.Flags().BoolVar(&enableTraces, "traces", false, "Include traces")

	return cmd
}

type telemetryLogEntry struct {
	Type           string            `json:"type"`
	Timestamp      string            `json:"timestamp"`
	TimestampNano  uint64            `json:"timestampNano"`
	Severity       string            `json:"severity"`
	SeverityNumber int32             `json:"severityNumber"`
	Service        string            `json:"service"`
	Resource       map[string]string `json:"resource"`
	Body           string            `json:"body"`
	Attributes     map[string]string `json:"attributes"`
}

type telemetryMetricEntry struct {
	Type       string            `json:"type"`
	Timestamp  string            `json:"timestamp"`
	Service    string            `json:"service"`
	Resource   map[string]string `json:"resource,omitempty"`
	Name       string            `json:"name"`
	Value      float64           `json:"value"`
	MetricType string            `json:"metricType"`
	Unit       string            `json:"unit,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

type telemetryTraceStatus struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

type telemetryTraceEntry struct {
	Type          string               `json:"type"`
	TraceID       string               `json:"traceId"`
	SpanID        string               `json:"spanId"`
	ParentSpanID  string               `json:"parentSpanId,omitempty"`
	Name          string               `json:"name"`
	Kind          string               `json:"kind"`
	StartTime     string               `json:"startTime"`
	EndTime       string               `json:"endTime"`
	StartTimeNano uint64               `json:"startTimeNano"`
	EndTimeNano   uint64               `json:"endTimeNano"`
	DurationMs    float64              `json:"durationMs"`
	Status        telemetryTraceStatus `json:"status"`
	Service       string               `json:"service"`
	Attributes    map[string]string    `json:"attributes,omitempty"`
	Resource      map[string]string    `json:"resource,omitempty"`
}

// emitMetricDataPoints extracts the latest value from a metric and emits one
// telemetryMetricEntry per metric (using the last data point's value).
func emitMetricDataPoints(emit func(any), m *metricspb.Metric, svc string, res map[string]string) {
	var value float64
	var metricType string
	var attrs map[string]string

	switch {
	case m.GetGauge() != nil:
		metricType = "gauge"
		dps := m.GetGauge().GetDataPoints()
		if len(dps) > 0 {
			dp := dps[len(dps)-1]
			value = numberDataPointValue(dp)
			attrs = kvMapFromKeyValues(dp.GetAttributes())
		}
	case m.GetSum() != nil:
		metricType = "sum"
		dps := m.GetSum().GetDataPoints()
		if len(dps) > 0 {
			dp := dps[len(dps)-1]
			value = numberDataPointValue(dp)
			attrs = kvMapFromKeyValues(dp.GetAttributes())
		}
	case m.GetHistogram() != nil:
		metricType = "histogram"
		dps := m.GetHistogram().GetDataPoints()
		if len(dps) > 0 {
			dp := dps[len(dps)-1]
			if dp.GetSum() != 0 && dp.GetCount() != 0 {
				value = dp.GetSum() / float64(dp.GetCount())
			}
			attrs = kvMapFromKeyValues(dp.GetAttributes())
		}
	case m.GetSummary() != nil:
		metricType = "summary"
		dps := m.GetSummary().GetDataPoints()
		if len(dps) > 0 {
			dp := dps[len(dps)-1]
			if dp.GetCount() != 0 {
				value = dp.GetSum() / float64(dp.GetCount())
			}
			attrs = kvMapFromKeyValues(dp.GetAttributes())
		}
	default:
		metricType = "unknown"
	}

	emit(telemetryMetricEntry{
		Type:       "metric",
		Timestamp:  time.Now().UTC().Format(time.RFC3339Nano),
		Service:    svc,
		Resource:   res,
		Name:       m.GetName(),
		Value:      value,
		MetricType: metricType,
		Unit:       m.GetUnit(),
		Attributes: attrs,
	})
}

// numberDataPointValue extracts the numeric value from a NumberDataPoint.
func numberDataPointValue(dp *metricspb.NumberDataPoint) float64 {
	switch dp.GetValue().(type) {
	case *metricspb.NumberDataPoint_AsDouble:
		return dp.GetAsDouble()
	case *metricspb.NumberDataPoint_AsInt:
		return float64(dp.GetAsInt())
	default:
		return 0
	}
}

func formatNanoUTC(nanos uint64) string {
	return time.Unix(0, int64(nanos)).UTC().Format(time.RFC3339Nano)
}

func severityTextAndNumber(sev logspb.SeverityNumber) (string, int32) {
	num := int32(sev)
	switch {
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_FATAL:
		return "FATAL", num
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_ERROR:
		return "ERROR", num
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_WARN:
		return "WARN", num
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_INFO:
		return "INFO", num
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG:
		return "DEBUG", num
	case sev >= logspb.SeverityNumber_SEVERITY_NUMBER_TRACE:
		return "TRACE", num
	default:
		return "UNSPECIFIED", num
	}
}

func kvMapFromResource(res *resourcepb.Resource) map[string]string {
	m := make(map[string]string)
	if res == nil {
		return m
	}
	for _, attr := range res.GetAttributes() {
		m[attr.GetKey()] = anyValueString(attr.GetValue())
	}
	return m
}

func kvMapFromKeyValues(kvs []*commonpb.KeyValue) map[string]string {
	m := make(map[string]string)
	for _, kv := range kvs {
		m[kv.GetKey()] = anyValueString(kv.GetValue())
	}
	return m
}

type githubReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type githubReleaseFull struct {
	TagName    string               `json:"tag_name"`
	Prerelease bool                 `json:"prerelease"`
	Assets     []githubReleaseAsset `json:"assets"`
}

func fetchAgentRelease(nightly bool) (*githubReleaseFull, error) {
	client := newGitHubAPIClient(30 * time.Second)

	if !nightly {
		req, err := newGitHubAPIGetRequest(githubReleasesURL)
		if err != nil {
			return nil, fmt.Errorf("creating GitHub API request: %w", err)
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("fetching latest release: %w", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
		}

		var release githubReleaseFull
		if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
			return nil, fmt.Errorf("decoding release: %w", err)
		}
		return &release, nil
	}

	// For nightly, list releases and find the latest prerelease.
	req, err := newGitHubAPIGetRequest("https://api.github.com/repos/wendylabsinc/wendy-agent/releases")
	if err != nil {
		return nil, fmt.Errorf("creating GitHub API request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}

	var releases []githubReleaseFull
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return nil, fmt.Errorf("decoding releases: %w", err)
	}

	for _, r := range releases {
		if r.Prerelease {
			return &r, nil
		}
	}

	return nil, fmt.Errorf("no nightly (prerelease) found")
}

// downloadReleaseAssetBytes downloads asset and returns its raw bytes,
// unmodified. Callers that need the extracted linux ELF (rather than the raw
// tarball) call extractAgentFromTarGz on the result themselves.
// The transfer has no deadline: it follows imageDownloadPolicy, like an OS
// image. Every attempt asks GitHub again, so it gets a fresh CDN URL.
func downloadReleaseAssetBytes(ctx context.Context, asset githubReleaseAsset) ([]byte, error) {
	var raw downloadBuffer
	if err := downloadResumable(ctx, asset.BrowserDownloadURL, &raw, 0, nil); err != nil {
		return nil, fmt.Errorf("downloading asset: %w", err)
	}
	return raw, nil
}

// reconnectAgentAfterRestart re-establishes a connection to the SAME device
// conn targets, after the agent has restarted. When the connection carries a
// Reconnect closure (cloud tunnel — pinned to a specific asset id) that is
// used, so the reconnect can never drift to a different device. Otherwise it
// re-dials the known host directly (LAN).
func reconnectAgentAfterRestart(ctx context.Context, conn *grpcclient.AgentConnection) (*grpcclient.AgentConnection, error) {
	if conn != nil && conn.Reconnect != nil {
		return conn.Reconnect(ctx)
	}
	if conn == nil {
		return nil, fmt.Errorf("cannot reconnect without the original device")
	}
	if conn.SimulatorName != "" {
		return waitForSimulatorAgent(ctx, conn.SimulatorName, conn.Addr, 60*time.Second)
	}
	addr := conn.Addr
	if addr == "" {
		addr = hostPort(conn.Host, defaultAgentPort)
	}
	return waitForAgentRestartKeyed(ctx, addr, conn.DevicePinKey)
}

// osUpdateOutcome reports what `device update`'s OS-update step did, so the
// caller can decide whether a --binary dev agent must be re-applied afterward
// (see shouldReapplyBinary).
type osUpdateOutcome struct {
	// applied is true when an OTA was streamed to the device (it is rebooting
	// into, or has rebooted into, the new image).
	applied bool
	// online is true when the device was confirmed back online within this run.
	// It is only ever set on the LAN path; the cloud path returns without
	// waiting for the reboot, so the caller cannot re-apply inline there.
	online bool
	// wantBuild holds the label and optional commit for the caller to check
	// once the --binary agent is back. Empty when there is nothing left to check.
	wantBuild osBuild
}

// maybeCheckOSUpdate runs the OS-update step for `device update` after the
// agent has been updated. preUpdateVersion is the version queried before the
// agent restart; it is used only for a cheap up-front gate, since whether a
// device runs WendyOS and has an OTA backend does not change across an agent
// update. priorConn must be a live connection to the just-restarted agent — it
// is used both to talk to the device and (via its Host/Reconnect) to re-dial
// the SAME device after the reboot, so this must not be nil once the gate
// passes. When artifactURLOverride is set, that exact artifact is applied
// (prompting unless assumeYes) instead of the manifest's latest; otherwise the
// device_type/storage_medium/os_version used for the decision are re-read from
// the agent we just installed — a newer agent can report a corrected
// device_type, so the pre-update snapshot may be stale. Non-WendyOS targets and
// devices without an OTA backend are skipped silently for automatic updates,
// and any failure to re-read or look up an automatic OS update is reported but
// non-fatal. An explicit --artifact-url or --pr is different: failure before
// the OS install is an error, so the command cannot claim agent-only success
// when the requested OS artifact was never applied. Either way, a driver add-on
// that cannot be staged stops the OS step with an error unless noDrivers, as
// in `os update`. The returned outcome
// reports whether an OTA was applied and whether the device came back online.
// With reapplyBinary the caller checks the installed build once the --binary
// agent is back, and a nightly or PR image stays on the stable channel.
func maybeCheckOSUpdate(ctx context.Context, preUpdateVersion *agentpb.GetAgentVersionResponse, priorConn *grpcclient.AgentConnection, nightly, assumeYes bool, artifactURLOverride string, prNumber int, reapplyBinary, noDrivers bool) (osUpdateOutcome, error) {
	explicitOS := artifactURLOverride != "" || prNumber > 0
	if preUpdateVersion == nil {
		if explicitOS {
			return osUpdateOutcome{}, fmt.Errorf("cannot apply the requested OS artifact: device version is unavailable")
		}
		return osUpdateOutcome{}, nil
	}
	if !isWendyOSUpdateTarget(preUpdateVersion) || !hasOTABackend(preUpdateVersion) {
		if explicitOS {
			return osUpdateOutcome{}, fmt.Errorf("cannot apply the requested OS artifact: device is not a WendyOS OTA target with an update backend")
		}
		return osUpdateOutcome{}, nil
	}
	// A pre-0.17.0 device cannot apply the new OTA artifact format and must be
	// reflashed. Refuse the OS step (so `device update` exits non-zero) while the
	// agent-binary update the caller already performed still stands — a --binary
	// dev agent lands, only the incompatible OS OTA is blocked.
	if err := requireReflashableOSVersion(preUpdateVersion.GetOsVersion()); err != nil {
		return osUpdateOutcome{}, err
	}

	// Any OS work needs a live connection to the just-restarted agent. Reconnect
	// to the SAME device (priorConn pins the cloud asset by id, so this can't
	// drift to another device); the device pulls the artifact straight from its
	// URL (e.g. GCS) while only the control stream is tunneled.
	fmt.Println("Checking for OS updates...")
	conn, err := reconnectAgentAfterRestart(ctx, priorConn)
	if err != nil {
		if explicitOS {
			return osUpdateOutcome{}, fmt.Errorf("reconnecting for the requested OS update: %w", err)
		}
		fmt.Printf("Could not check for OS updates: %v\n", err)
		return osUpdateOutcome{}, nil
	}
	defer conn.Close()

	// The OS version running before this update, for the post-reboot outcome
	// check (reportOSUpdateOutcome). The agent update just applied does not
	// change the OS, so the version carried in preUpdateVersion is the
	// pre-OS-update OS; the auto-select branch below refreshes it from the
	// just-restarted agent.
	preUpdateOSVersion := preUpdateVersion.GetOsVersion()

	var otaURL string
	var wantBuild osBuild
	var backToRelease bool
	// What the driver pre-flight needs; an explicit artifact has a target
	// version only when it is a published one.
	deviceType := preUpdateVersion.GetDeviceType()
	var targetVersion string
	driverPR := prNumber
	if artifactURLOverride != "" {
		// Explicit artifact: apply it as-is, no manifest lookup or version
		// comparison (mirrors `os update --artifact-url`). Still refuse a
		// stack-mismatched artifact — it is guaranteed to fail on the device.
		if err := osUpdateStackMismatch(preUpdateVersion, artifactURLOverride); err != nil {
			return osUpdateOutcome{}, err
		}
		if !assumeYes {
			if !isInteractiveTerminal() {
				return osUpdateOutcome{}, fmt.Errorf("--artifact-url requires --yes when stdin is not a terminal")
			}
			if !confirmDefaultNoFn(fmt.Sprintf("Apply OS update from %s?", artifactURLOverride)) {
				fmt.Println("Skipping OS update.")
				return osUpdateOutcome{}, nil
			}
		}
		otaURL = artifactURLOverride
		if !noDrivers {
			// The manifest is keyed by the device type the just-installed agent
			// reports; an older agent may have reported another.
			if v, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{}); err == nil && v.GetDeviceType() != "" {
				deviceType = v.GetDeviceType()
			}
			targetVersion, driverPR = releaseOfArtifact(ctx, deviceType, artifactURLOverride)
		}
	} else {
		// Re-read the version from the just-installed agent: its reported
		// device_type is the value that must match the OTA manifest key, and a
		// newer agent may report it correctly where an older one did not.
		versionResp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
		if err != nil {
			if prNumber > 0 {
				return osUpdateOutcome{}, fmt.Errorf("reading the device version for the PR %d OS update: %w", prNumber, err)
			}
			fmt.Printf("Could not check for OS updates: %v\n", err)
			return osUpdateOutcome{}, nil
		}

		deviceType = versionResp.GetDeviceType()
		if deviceType == "" {
			if prNumber > 0 {
				return osUpdateOutcome{}, fmt.Errorf("device did not report a device type; cannot resolve the PR %d OS image", prNumber)
			}
			// No device type → cannot auto-select the GCS artifact; skip quietly.
			return osUpdateOutcome{}, nil
		}

		u, latestVer, commit, err := resolveOTA(prNumber, deviceType, versionResp.GetStorageMedium(), nightly)
		if err != nil {
			// A --pr update must resolve to that PR's build or fail outright.
			if prNumber > 0 {
				return osUpdateOutcome{}, err
			}
			fmt.Printf("Could not check for OS updates: %v\n", err)
			return osUpdateOutcome{}, nil
		}

		currentOS, currentBuild := versionResp.GetOsVersion(), updateBuildOf(versionResp)
		preUpdateOSVersion = currentOS
		fromVer := strings.TrimPrefix(osVersionWithBuild(currentOS, currentBuild), "WendyOS-")
		if currentOS == "" {
			fromVer = "unknown"
		}

		// --binary keeps a nightly or PR image on the stable channel.
		decisionBuild := currentBuild
		if reapplyBinary && !nightly {
			decisionBuild = osBuild{}
		}
		backToRelease = !nightly && prNumber == 0 && replacedByRelease(currentOS, decisionBuild, latestVer)
		decision := decideOSUpdate(prNumber, currentOS, decisionBuild, latestVer, nightly, assumeYes, isInteractiveTerminal())

		// Don't offer an update the device is guaranteed to reject (e.g. a
		// wendyos-update release for a device whose image predates the
		// wendyos-update stack): explain instead of
		// prompting. Checked after already-current so an up-to-date device is
		// not warned about an artifact it would never install. Non-fatal — the
		// agent update above already succeeded.
		if decision != osActionAlreadyCurrent {
			if err := osUpdateStackMismatch(versionResp, u); err != nil {
				fmt.Printf("An OS update is available (%s), but it cannot be applied to this device: %v\n", latestVer, err)
				return osUpdateOutcome{}, nil
			}
		}

		switch decision {
		case osActionAlreadyCurrent:
			// Unreachable under --pr: decideOSUpdate never returns AlreadyCurrent
			// for prNumber > 0, so the plain-channel message is always accurate.
			fmt.Printf("OS is already at the latest version (%s).\n", osVersionWithBuild(currentOS, currentBuild))
			return osUpdateOutcome{}, nil
		case osActionReportOnly:
			if prNumber > 0 {
				// The default text suggests plain `wendy os update`, which would
				// not install the PR build — steer to a --yes re-run instead.
				fmt.Printf("PR %d OS image available (%s). Re-run with --yes to apply.\n", prNumber, latestVer)
				return osUpdateOutcome{}, nil
			}
			fmt.Printf("OS update available (%s). Re-run with --yes or run 'wendy os update' to apply.\n", latestVer)
			return osUpdateOutcome{}, nil
		case osActionApply:
			// fall through to apply
		case osActionPrompt:
			ensureDeviceWiFiForOSUpdate(ctx, conn)
			prompt := fmt.Sprintf("OS update available (%s → %s). Apply now?", fromVer, latestVer)
			if prNumber > 0 {
				prompt = fmt.Sprintf("Install PR %d OS image (%s → %s)? It is an unhardened debug build.", prNumber, fromVer, latestVer)
			}
			if !confirmDefaultNoFn(prompt) {
				fmt.Println("Skipping OS update. Run 'wendy os update' to apply later.")
				return osUpdateOutcome{}, nil
			}
		}
		otaURL = u
		targetVersion = latestVer
		wantBuild = osBuild{label: installedOSBuild(prNumber, latestVer), commit: commit}
	}

	// Last point before the device downloads the image, as in `os update`.
	pf := warnDriverAddonsBeforeUpdate(ctx, conn, deviceType, targetVersion, "", driverPR, !noDrivers, deviceDownloadsImage)
	if !noDrivers && pf.blocking() {
		// --yes promises no prompts, so it stops where a terminal would ask.
		if err := confirmDriverPreflight(pf, isInteractiveTerminal() && !assumeYes); err != nil {
			if errors.Is(err, ErrUserCancelled) {
				fmt.Println("Skipping OS update.")
				return osUpdateOutcome{}, nil
			}
			return osUpdateOutcome{}, err
		}
	}

	if osUpdateThroughCloud(ctx, conn) {
		if err := streamOSUpdate(ctx, conn, otaURL, "", noDrivers || pf.blocking()); err != nil {
			return osUpdateOutcome{}, err
		}
		fmt.Println("OS update applied; the device is rebooting. Reconnect once it is back online.")
		return osUpdateOutcome{applied: true}, nil
	}
	baseline := readOSUpdateBaseline(ctx, conn)
	baseline.preVersion = preUpdateOSVersion
	if !reapplyBinary {
		baseline.wantBuild, wantBuild = wantBuild, osBuild{}
	}
	recordCleared, err := applyOSUpdate(ctx, conn, otaURL, noDrivers || pf.blocking())
	baseline.recordCleared = recordCleared
	if err != nil {
		return osUpdateOutcome{}, err
	}
	fmt.Println("WendyOS update applied. Device is rebooting...")
	if err := waitForDeviceOnline(ctx, conn); err != nil {
		return osUpdateOutcome{applied: true}, err
	}
	fmt.Println("Device is back online.")
	// The device coming back online does NOT mean the update stuck — a rollback
	// also reboots and reconnects. Query the recorded outcome and surface a
	// rollback as an error so `wendy device update` exits non-zero instead of
	// silently reporting success (mirrors `wendy os update`).
	if err := reportOSUpdateOutcome(ctx, conn, preUpdateOSVersion, baseline); err != nil {
		return osUpdateOutcome{applied: true, online: true}, err
	}
	if backToRelease {
		takeAgentBackToRelease(ctx, conn)
	}
	return osUpdateOutcome{applied: true, online: true, wantBuild: wantBuild}, nil
}

// ensureDeviceWiFiForOSUpdate passively checks the device's WiFi before the
// interactive OS-update prompt: the device downloads the OS image itself, so an
// offline device fails the update with an opaque wendyos-update DNS error.
// Connected → say nothing. Not connected → explain, then walk the user through
// joining a network with the device-side scan picker + password prompt (the
// same UX the installer uses). Best-effort throughout: a status error (older
// agent, macOS target), an esc'd picker, or a failed join never blocks the
// update prompt — a wired device is fine without WiFi.
func ensureDeviceWiFiForOSUpdate(ctx context.Context, conn *grpcclient.AgentConnection) {
	if osUpdateThroughCloud(ctx, conn) || isLoopbackHost(conn.Host) {
		return
	}
	status, err := conn.AgentService.GetWiFiStatus(ctx, &agentpb.GetWiFiStatusRequest{})
	if err != nil || status.GetConnected() {
		return
	}

	fmt.Println(tui.WarningMessage("This device is not connected to WiFi, and it downloads the OS image itself — without internet the update will fail."))
	fmt.Println(tui.InfoMessage("Pick a network to connect it now (esc to skip if the device has wired internet)."))

	ssid, err := pickWifiNetwork(ctx, &SelectedDevice{Agent: conn})
	if err != nil {
		if !errors.Is(err, ErrUserCancelled) {
			fmt.Println(tui.WarningMessage(fmt.Sprintf("WiFi selection failed: %v", err)))
		}
		return
	}
	// Offer the saved password from the macOS keychain first, exactly like the
	// installer's WiFi flow; fall back to typing it.
	password := ""
	if supportsKeychainLookup {
		if useKeychain, cerr := confirmKeychainLookup(ssid); cerr == nil && useKeychain {
			if pw, kerr := lookupKeychainPassword(ssid); kerr == nil && pw != "" {
				fmt.Println("Using saved password from keychain.")
				password = pw
			} else {
				fmt.Println("Password not available from keychain.")
			}
		}
	}
	if password == "" {
		password, err = promptWifiPassword(ssid)
		if err != nil {
			return
		}
	}

	fmt.Println(tui.InfoMessage(fmt.Sprintf("Connecting the device to %s...", ssid)))
	resp, err := conn.AgentService.ConnectToWiFi(ctx, &agentpb.ConnectToWiFiRequest{Ssid: ssid, Password: password})
	switch {
	case err != nil:
		fmt.Println(tui.WarningMessage(fmt.Sprintf("Could not connect to %s: %v", ssid, err)))
	case !resp.GetSuccess():
		fmt.Println(tui.WarningMessage(fmt.Sprintf("Could not connect to %s: %s", ssid, resp.GetErrorMessage())))
	default:
		cliSuccess("Device connected to %s.", ssid)
	}
}

// shouldReapplyBinary reports whether `device update` should re-upload the
// user-provided --binary agent after the OS update. It re-applies only when the
// user explicitly passed --binary (a deliberate dev-agent override) AND an OS
// update was actually applied AND the device came back online in this run. The
// auto-download path is intentionally excluded: re-pushing a downloaded release
// over the new image's bundled agent could silently downgrade it. The cloud
// path (applied but not online here) is excluded too — there is no reboot to
// wait on inline — and the caller prints guidance to re-run instead.
func shouldReapplyBinary(binaryProvided bool, outcome osUpdateOutcome) bool {
	return binaryProvided && outcome.applied && outcome.online
}

// The root command enables JSON automatically when there is no terminal, and
// device update's JSON path stops before OS work. --artifact-url, --pr and
// --yes ask for the OS step, so they switch automatic JSON back to text. An
// explicit --json stays agent-only: it refuses an OS artifact before any agent
// upload and keeps --yes agent-only, which scripts rely on.
func prepareExplicitDeviceOSOutput(cmd *cobra.Command, artifactURL string, prNumber int, assumeYes bool) error {
	if !jsonOutput || (artifactURL == "" && prNumber <= 0 && !assumeYes) {
		return nil
	}
	if cmd.Root().PersistentFlags().Changed("json") {
		switch {
		case artifactURL != "":
			return fmt.Errorf("--artifact-url cannot be combined with --json: device update JSON mode skips OS updates")
		case prNumber > 0:
			return fmt.Errorf("--pr cannot be combined with --json: the OS-update step is skipped in JSON mode")
		}
		return nil
	}
	jsonOutput = false
	return nil
}

func newDeviceUpdateCmd() *cobra.Command {
	var binaryPath string
	var nightly bool
	var assumeYes bool
	var artifactURL string
	var prNumber int
	var noDrivers bool

	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update the agent binary and WendyOS on the target device",
		Long: "Updates the agent binary on the device (downloaded from GitHub, or --binary for a local file), then checks for a newer WendyOS image. " +
			"When an OS update is available it prompts before applying (default no); use --yes to apply without prompting. " +
			"Without a terminal, output is JSON and only the agent is updated unless --yes, --pr or --artifact-url asks for the OS step (--pr and --artifact-url then also need --yes); with --json=false and none of those flags, it reports the available update without applying it. An explicit --json updates only the agent: --yes does not reach the OS step, and --pr or --artifact-url is refused. " +
			"--nightly selects the nightly channel for both the agent and the OS. " +
			"--artifact-url applies a specific OS update artifact instead of the manifest's latest; this works over the cloud tunnel (the device downloads the artifact directly from the URL). " +
			"--pr N applies the OS image built by wendyos-builder PR #N instead of the manifest's latest — an unhardened debug build for testing PRs on hardware; it also works over the cloud tunnel. --pr cannot be combined with --artifact-url or an explicit --json. " +
			"Before applying, installed driver add-ons are staged for the new kernel; --no-drivers updates even if one cannot be. " +
			"macOS agents receive the signed app-bundle zip (wendy-agent-macos-<arch>.zip) instead of a Linux binary; --binary accepts one of those zips for dev pushes to a Mac agent.",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := robotAgentMaintenanceContext(cmd.Context())

			if prNumber > 0 && artifactURL != "" {
				return fmt.Errorf("--pr cannot be combined with --artifact-url")
			}
			autoJSON := jsonOutput && !cmd.Root().PersistentFlags().Changed("json")
			if err := prepareExplicitDeviceOSOutput(cmd, artifactURL, prNumber, assumeYes); err != nil {
				return err
			}
			// Without a terminal the PR image could only be reported, which
			// would exit 0 without installing it; fail before touching the device.
			if prNumber > 0 && !assumeYes && !isInteractiveTerminal() {
				return usageErrorf("--pr requires --yes when not run from a terminal")
			}
			if prNumber > 0 {
				fmt.Fprintln(cmd.ErrOrStderr(), tui.WarningMessage("PR images are unhardened debug builds (passwordless root, SSH on). Do not use in production."))
			}

			connectOpts := []resolveOption{ExcludeProviders("local", "docker", "wendy-lite"), SuppressUpdateCheck()}
			// Leaving automatic JSON must not open the device picker: like the
			// JSON run it replaces, a missing --device stays a no_device error.
			if autoJSON && !jsonOutput {
				connectOpts = append(connectOpts, NonInteractive())
			}
			conn, err := connectToAgent(ctx, connectOpts...)
			if err != nil {
				return err
			}
			defer func() {
				if conn != nil {
					_ = conn.Close()
				}
			}()

			var preUpdateVersion *agentpb.GetAgentVersionResponse
			// Set on the auto-download path when the device already runs (at
			// least) the version we would fetch, so we report that honestly and
			// skip the no-op re-upload + agent restart.
			agentAlreadyCurrent := false

			var binaryData []byte
			// Set on the auto-download path; used to verify an upload whose
			// confirmation was lost when the agent restarted mid-stream.
			var expectedAgentVersion string

			if binaryPath != "" {
				binaryData, err = os.ReadFile(binaryPath)
				if err != nil {
					return fmt.Errorf("reading binary: %w", err)
				}

				// Validate the local artifact against the device's OS/architecture.
				// If the device is provisioned and only exposes ProvisioningService
				// on plaintext, GetAgentVersion may be unavailable — skip validation
				// in that case rather than blocking the upload.
				versionResp, versionErr := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
				if versionErr == nil {
					preUpdateVersion = versionResp
					deviceArch := versionResp.GetCpuArchitecture()
					if deviceArch != "" {
						if err := checkLocalAgentArtifact(binaryData, versionResp.GetOs(), deviceArch); err != nil {
							return err
						}
					}
				}
			} else {
				// Auto-download: detect arch, resolve the release version, and
				// download the binary only when the device isn't already on it.
				if !jsonOutput {
					fmt.Println(tui.InfoMessage("Detecting device architecture..."))
				}
				versionResp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
				if err != nil {
					return fmt.Errorf("getting device info: %w", err)
				}
				preUpdateVersion = versionResp

				arch := versionResp.GetCpuArchitecture()
				osName := versionResp.GetOs()
				if arch == "" {
					return fmt.Errorf("device did not report CPU architecture; use --binary to provide the binary manually")
				}
				if !jsonOutput {
					fmt.Printf("%s %s\n", tui.Dim("Architecture:"), tui.Value(arch))
				}

				// Resolve the version first — this reads only manifest/release
				// metadata, so an already-current device never downloads the
				// tarball. Record it so an upload whose confirmation was lost to
				// a mid-stream agent restart can still be verified.
				resolvedVer, source, err := resolveAgentVersionFn(nightly)
				if err != nil {
					return fmt.Errorf("resolving agent version: %w", err)
				}
				expectedAgentVersion = resolvedVer
				if !jsonOutput {
					fmt.Printf("%s %s %s\n", tui.Dim("Release:"), tui.Value(resolvedVer), tui.Dim("(from "+source+")"))
				}
				// Reported >= resolved means the device is already at (or ahead
				// of) the version we'd install; nothing to upload. A dev build
				// compares as newest, but an explicit update must overwrite it
				// with the release, so dev builds never count as current here.
				agentAlreadyCurrent = !version.IsDev(preUpdateVersion.GetVersion()) &&
					agentUpdateVerified(preUpdateVersion.GetVersion(), resolvedVer)

				if !agentAlreadyCurrent {
					if !jsonOutput {
						releaseType := "stable"
						if nightly {
							releaseType = "nightly"
						}
						fmt.Println(tui.InfoMessage(fmt.Sprintf("Fetching latest %s agent for %s...", releaseType, agentPlatformLabel(osName, arch))))
					}
					var actualAgentVersion string
					binaryData, actualAgentVersion, _, err = resolveAgentArtifactFn(ctx, osName, arch, nightly)
					if err != nil {
						return fmt.Errorf("resolving agent binary: %w", err)
					}
					if err := checkDarwinArtifactVersion(osName, resolvedVer, actualAgentVersion); err != nil {
						return err
					}
				}
			}

			// Hash the binary we're about to upload. Skipped when already
			// current: no binary was downloaded and no upload happens.
			var sha256Hash string
			var verificationSHA string
			if !agentAlreadyCurrent {
				h := sha256.Sum256(binaryData)
				sha256Hash = hex.EncodeToString(h[:])
				verificationSHA = sha256Hash
				if strings.EqualFold(preUpdateVersion.GetOs(), "darwin") {
					verificationSHA, err = darwinAgentExecutableSHA256(binaryData)
					if err != nil {
						return fmt.Errorf("inspecting macOS agent bundle: %w", err)
					}
				}
			}

			if agentAlreadyCurrent {
				if jsonOutput {
					resp := map[string]string{
						"status":  "up-to-date",
						"message": "Agent is already up to date.",
						"version": preUpdateVersion.GetVersion(),
					}
					b, err := json.Marshal(resp)
					if err != nil {
						return fmt.Errorf("failed to marshal JSON response: %w", err)
					}
					fmt.Println(string(b))
					// OS update check is skipped in JSON mode to keep output stable.
					return nil
				}
				fmt.Println(tui.SuccessMessage(fmt.Sprintf("Agent is already up to date (%s).", preUpdateVersion.GetVersion())))
			} else {
				// An unconfirmed upload is not a failure: the agent restarts the
				// moment the binary lands, which can drop the stream before its
				// ack arrives. Reconnect below and verify what the device runs.
				uploadErr := uploadAgentBinary(ctx, conn.AgentService, binaryData, sha256Hash, jsonOutput)
				var refused *agentCheckRefusedError
				switch {
				case errors.As(uploadErr, &refused):
					// Refused before anything switched. The release can wait;
					// the OS update need not.
					if jsonOutput {
						printRejectedJSON(uploadErr, preUpdateVersion.GetVersion())
						return uploadErr
					}
					if binaryPath != "" {
						return uploadErr
					}
					fmt.Println(tui.WarningMessage(fmt.Sprintf("%v; the device kept agent %s.", uploadErr, preUpdateVersion.GetVersion())))
				case uploadErr != nil && !errors.Is(uploadErr, errAgentUpdateUnconfirmed):
					return uploadErr
				case uploadErr != nil && !jsonOutput:
					fmt.Println(tui.InfoMessage("The connection dropped before the agent confirmed the update — verifying what the device is running..."))
				}

				if refused == nil {
					// Keep the connection to the just-restarted agent. maybeCheckOSUpdate
					// needs a live conn (and its Host/Reconnect) both to drive the OS
					// update and to re-dial the SAME device after the reboot; passing nil
					// here would nil-deref once the OS-update gate lets a device through.
					reconnect := updatedAgentReconnectFunc(ctx, conn)
					restartTimeout := agentRestartTimeoutForConn(conn, preUpdateVersion.GetOs())
					if conn != nil {
						_ = conn.Close()
						conn = nil
					}
					var reportedVersion string
					if preUpdateVersion.GetSupervision() != nil {
						// The supervisor judges the new agent and may already have fallen
						// back when the CLI reconnects, so its verdict is the outcome. The
						// polling is also the remote confirm the trial waits for.
						announce := announceAgentCheck(os.Stdout)
						if jsonOutput {
							announce = func() {}
						}
						var verdict agentVerdict
						verdict, conn, err = awaitAgentVerdict(ctx, nil, reconnect, sha256Hash, announce)
						if err != nil {
							if jsonOutput {
								printRejectedJSON(err, verdict.Running)
							}
							return err
						}
						reportedVersion = verdict.Running
					} else {
						conn, err = awaitAgentRestart(ctx, reconnect, restartTimeout, jsonOutput)
						if err != nil {
							return err
						}

						// A successful reconnect proves reachability, not that the
						// swap landed — always check what the device actually runs
						// before claiming success (a silent no-op or rollback still
						// reports the old binary here). The darwin artifact is an
						// app-bundle ZIP, so compare the executable inside that ZIP with
						// the executable hash snapshotted by the Mac agent at launch. This
						// proves both the swap and the restart; older agents leave it empty.
						// The verify window
						// matches the restart budget so a mismatch re-poll can
						// outlast a lingering old agent.
						requireHash := strings.EqualFold(preUpdateVersion.GetOs(), "darwin")
						verified, verifyErr := verifyAgentAfterUpdate(ctx, conn.AgentService, verificationSHA, expectedAgentVersion,
							agentVerifyWaitOptions{
								Timeout:     restartTimeout,
								RequireHash: requireHash,
							})
						if verifyErr != nil {
							return verifyErr
						}
						reportedVersion = verified.Version
					}

					if jsonOutput {
						resp := map[string]string{
							"status":  "success",
							"message": "Agent updated successfully.",
							"version": reportedVersion,
						}
						b, err := json.Marshal(resp)
						if err != nil {
							return fmt.Errorf("failed to marshal JSON response: %w", err)
						}
						fmt.Println(string(b))
						// OS update check is skipped in JSON mode to keep output stable.
						return nil
					}
					successMsg := "Agent updated successfully."
					if reportedVersion != "" {
						successMsg = fmt.Sprintf("Agent updated successfully (agent reports %s).", reportedVersion)
					}
					fmt.Println(tui.SuccessMessage(successMsg))
				}
			}

			var outcome osUpdateOutcome
			if conn != nil {
				// A Mac agent exits here silently: maybeCheckOSUpdate's
				// !isWendyOSUpdateTarget gate rejects a non-"WendyOS-" os_version
				// and empty device_type before any reconnect/network call, so
				// `device update` on a Mac only ever updates the agent binary.
				outcome, err = maybeCheckOSUpdateFn(ctx, preUpdateVersion, conn, nightly, assumeYes, artifactURL, prNumber, binaryPath != "", noDrivers)
				if err != nil {
					return err
				}
			}

			// A --binary dev agent does not survive an OS update on its own: the
			// updated image ships its own bundled agent. Re-upload the same binary
			// so the agent the user explicitly asked for is what ends up running.
			if binaryPath != "" && outcome.applied && !outcome.online {
				// Cloud path: the reboot is in flight and we did not wait for it,
				// so we cannot re-apply inline. Tell the user how to restore it.
				fmt.Println(tui.InfoMessage(cloudBinaryHint(binaryPath, preUpdateVersion.GetSupervision() != nil)))
			}
			if shouldReapplyBinary(binaryPath != "", outcome) {
				fmt.Println(tui.InfoMessage("Re-applying your --binary agent onto the updated OS..."))
				reapplied, err := reapplyBinaryAfterOSUpdate(ctx, conn, preUpdateVersion.GetOs(), binaryData, sha256Hash, jsonOutput)
				if err != nil {
					return fmt.Errorf("re-applying --binary after OS update: %w", err)
				}
				if reapplied.Note != "" {
					fmt.Println(tui.InfoMessage(reapplied.Note))
				} else if reapplied.HashVerified {
					fmt.Println(tui.SuccessMessage(fmt.Sprintf(
						"Dev agent re-applied; the device is running your binary (version %s).", reapplied.Version)))
				} else {
					// No hash means nothing was proven — the running agent
					// could still be the updated image's bundled one.
					fmt.Println(tui.InfoMessage(fmt.Sprintf(
						"Re-applied your --binary agent, but the running agent (version %s) does not report a binary hash, "+
							"so the re-apply could not be verified — it may still be the OS image's bundled agent.", reapplied.Version)))
				}
			}
			// With --binary the build is checked last, by the agent that stays: a wrong
			// build must not block the re-apply, and the --binary agent may report a
			// build the image's own agent cannot.
			return reportRunningOSBuild(ctx, conn, outcome.wantBuild)
		},
	}

	cmd.Flags().StringVar(&binaryPath, "binary", "", "Path to a local agent binary to upload (skips download); re-applied after an OS update so it survives the reboot")
	cmd.Flags().BoolVar(&nightly, "nightly", false, "Use the latest nightly (prerelease) build for both the agent and the OS")
	cmd.Flags().BoolVarP(&assumeYes, "yes", "y", false, "Apply an available OS update without prompting")
	cmd.Flags().StringVar(&artifactURL, "artifact-url", "", "Apply this OS update artifact URL instead of the manifest's latest")
	cmd.Flags().IntVar(&prNumber, "pr", 0, "OTA-update the OS to the image built by wendyos-builder PR #N (debug build; mutually exclusive with --artifact-url and an explicit --json)")
	cmd.Flags().BoolVar(&noDrivers, "no-drivers", false,
		"Update the OS even if driver add-ons cannot be staged for the target kernel; skips this command's staging and its confirmation")

	return cmd
}

func checkELFArchitecture(data []byte, deviceArch string) error {
	// Only amd64 and arm64 are supported targets.
	switch deviceArch {
	case "amd64", "arm64":
		// supported, continue
	default:
		return fmt.Errorf("device reports unsupported architecture %q; only amd64 and arm64 are supported", deviceArch)
	}

	// ELF magic + header fields up to e_machine occupy 20 bytes.
	if len(data) < 20 {
		return nil
	}
	if data[0] != 0x7f || data[1] != 'E' || data[2] != 'L' || data[3] != 'F' {
		return nil // not an ELF binary — skip check
	}

	// Respect EI_DATA (byte 5) when reading the 2-byte e_machine field at offset 18.
	const (
		elfDataLittle = 1 // ELFDATA2LSB
		elfDataBig    = 2 // ELFDATA2MSB

		emX86_64  = 62  // EM_X86_64  → amd64
		emAArch64 = 183 // EM_AARCH64 → arm64
	)

	var machine uint16
	switch data[5] {
	case elfDataLittle:
		machine = uint16(data[18]) | uint16(data[19])<<8
	case elfDataBig:
		machine = uint16(data[18])<<8 | uint16(data[19])
	default:
		return nil // unknown ELF endianness — skip check
	}

	var binaryArch string
	switch machine {
	case emX86_64:
		binaryArch = "amd64"
	case emAArch64:
		binaryArch = "arm64"
	default:
		return nil // unrecognised ELF machine type — let the device decide
	}

	if binaryArch != deviceArch {
		return fmt.Errorf("binary is %s but device is %s; provide the correct binary with --binary", binaryArch, deviceArch)
	}
	return nil
}

// isZipArchive reports whether data begins with the zip local-file-header
// magic "PK\x03\x04" (what ditto -c -k produces).
func isZipArchive(data []byte) bool {
	return len(data) >= 4 && data[0] == 'P' && data[1] == 'K' && data[2] == 0x03 && data[3] == 0x04
}

// darwinAgentExecutableSHA256 extracts and hashes the executable the Mac agent
// will launch from the uploaded app-bundle ZIP. The relaunched agent reports
// the hash of its mapped executable, making even same-version dev updates
// distinguishable from the process that performed the on-disk replacement.
func darwinAgentExecutableSHA256(data []byte) (string, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("opening ZIP: %w", err)
	}

	var executable *zip.File
	for _, file := range archive.File {
		name := path.Clean(strings.TrimPrefix(file.Name, "./"))
		parts := strings.Split(name, "/")
		if len(parts) != 4 || !strings.HasSuffix(parts[0], ".app") ||
			parts[1] != "Contents" || parts[2] != "MacOS" || parts[3] != "WendyAgentMac" {
			continue
		}
		if executable != nil {
			return "", errors.New("ZIP contains more than one WendyAgentMac executable")
		}
		executable = file
	}
	if executable == nil {
		return "", errors.New("ZIP does not contain a top-level WendyAgentMac.app executable")
	}

	reader, err := executable.Open()
	if err != nil {
		return "", fmt.Errorf("opening WendyAgentMac executable: %w", err)
	}
	defer reader.Close()

	h := sha256.New()
	if _, err := io.Copy(h, reader); err != nil {
		return "", fmt.Errorf("hashing WendyAgentMac executable: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// isELFBinary reports whether data begins with the ELF magic (0x7f 'E' 'L'
// 'F'). This only sniffs the container format, not architecture — amd64 and
// arm64 ELF binaries both match. Architecture is validated separately by
// checkELFArchitecture.
func isELFBinary(data []byte) bool {
	return len(data) >= 4 && data[0] == 0x7f && data[1] == 'E' && data[2] == 'L' && data[3] == 'F'
}

// isMachOBinary reports the thin and universal Mach-O magic values. A local
// macOS CLI executable is not a Linux agent binary; accepting it as a generic
// non-ELF payload would install bytes that systemd cannot execute and strand
// the device's agent.
func isMachOBinary(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	switch string(data[:4]) {
	case "\xfe\xed\xfa\xce", "\xce\xfa\xed\xfe", // 32-bit thin, big/little endian
		"\xfe\xed\xfa\xcf", "\xcf\xfa\xed\xfe", // 64-bit thin, big/little endian
		"\xca\xfe\xba\xbe", "\xbe\xba\xfe\xca", // 32-bit universal, big/little endian
		"\xca\xfe\xba\xbf", "\xbf\xba\xfe\xca": // 64-bit universal, big/little endian
		return true
	default:
		return false
	}
}

// checkLocalAgentArtifact validates a --binary payload against the device OS,
// so a mismatched artifact (a Linux ELF pushed to a Mac, or a macOS zip pushed
// to a Linux box) is caught locally instead of failing deep inside the agent's
// UpdateAgent stream. On darwin only the container format is checked — the
// Swift agent itself verifies the zip's contents (sha256, codesign) once it
// lands. On every other OS, architecture validation is delegated unchanged to
// checkELFArchitecture, which stays lenient toward non-ELF payloads (shell
// wrapper scripts, etc.).
func checkLocalAgentArtifact(data []byte, deviceOS, deviceArch string) error {
	if strings.EqualFold(deviceOS, "darwin") {
		if isZipArchive(data) {
			return nil
		}
		if isELFBinary(data) {
			return fmt.Errorf("this device runs macOS; --binary must be the wendy-agent-macos-%s-<version>.zip app bundle "+
				"(build one with swift/Scripts/Build.sh), not a Linux agent binary", deviceArch)
		}
		return errors.New("this device runs macOS; --binary must be a wendy-agent-macos zip app bundle")
	}
	if isMachOBinary(data) {
		osLabel := deviceOS
		if osLabel == "" {
			osLabel = "Linux"
		}
		return fmt.Errorf("--binary is a macOS Mach-O executable, but this device runs %s; provide the Wendy agent Linux ELF binary", osLabel)
	}

	if isZipArchive(data) {
		osLabel := deviceOS
		if osLabel == "" {
			osLabel = "linux"
		}
		return fmt.Errorf("--binary looks like a macOS agent zip, but this device runs %s; provide the wendy-agent Linux binary", osLabel)
	}
	return checkELFArchitecture(data, deviceArch)
}

type agentRestartWaitOptions struct {
	InitialDelay time.Duration
	Timeout      time.Duration
	PollInterval time.Duration
}

const (
	defaultAgentRestartInitialDelay = time.Second
	defaultAgentRestartTimeout      = 20 * time.Second
	defaultAgentRestartPollInterval = time.Second

	// darwinAgentRestartTimeout gives the Mac agent longer than a Linux
	// systemd unit swap: it unzips the app-bundle zip, codesign-verifies it,
	// atomically swaps it in, and relaunches a GUI app.
	darwinAgentRestartTimeout = 60 * time.Second
)

// agentRestartTimeoutFor returns how long awaitAgentRestart should wait for
// the agent to come back after an upload, based on the device's reported OS.
func agentRestartTimeoutFor(osName string) time.Duration {
	if strings.EqualFold(osName, "darwin") {
		return darwinAgentRestartTimeout
	}
	return defaultAgentRestartTimeout
}

// agentRestartTimeoutForConn is agentRestartTimeoutFor for the device that
// conn reaches. A Cloud tunnel connection (one with a pinned Reconnect) gets at
// least cloudAgentRestartTimeout, the window its own restart wait
// (waitForCloudDeviceRestart) is built for. The Linux default is sized for a
// LAN and would cut that wait short: through Cloud, the new agent must
// register with the relay again before a tunnel can reach it.
func agentRestartTimeoutForConn(conn *grpcclient.AgentConnection, osName string) time.Duration {
	timeout := agentRestartTimeoutFor(osName)
	if conn != nil && conn.Reconnect != nil && timeout < cloudAgentRestartTimeout {
		return cloudAgentRestartTimeout
	}
	return timeout
}

// uploadSpinnerDone keeps "Error:" off the spinner for outcomes the caller
// goes on from: an unconfirmed upload and a refusal that changed nothing.
func uploadSpinnerDone(err error) tui.SpinnerDoneMsg {
	var refused *agentCheckRefusedError
	if errors.Is(err, errAgentUpdateUnconfirmed) || errors.As(err, &refused) {
		return tui.SpinnerDoneMsg{Result: err}
	}
	return tui.SpinnerDoneMsg{Err: err}
}

// uploadAgentBinary uploads binaryData to the device, showing a spinner when
// interactive and a plain status line otherwise (nothing extra in JSON mode).
// It is the shared upload used by both `device update`'s initial agent update
// and the post-OS-update --binary re-apply, so the two stay in lockstep.
func uploadAgentBinary(ctx context.Context, agentService agentpb.WendyAgentServiceClient, binaryData []byte, sha256Hash string, jsonOutput bool) error {
	if isInteractiveTerminal() && !jsonOutput {
		s := tui.NewSpinner("Uploading agent binary...")
		if progressHintsOff(ctx) {
			s = s.WithoutHints()
		}
		p := tui.NewProgressProgram(s)

		go func() {
			p.Send(uploadSpinnerDone(deviceUpdateUpload(ctx, agentService, binaryData, sha256Hash)))
		}()

		finalModel, runErr := tui.RunProgram(p)
		if runErr != nil {
			return fmt.Errorf("TUI error: %w", runErr)
		}
		model := finalModel.(tui.SpinnerModel)
		result, updateErr := model.Result()
		if updateErr != nil {
			return updateErr
		}
		if err, ok := result.(error); ok {
			return err
		}
		return nil
	}
	if !jsonOutput {
		fmt.Println(tui.InfoMessage("Uploading agent binary..."))
	}
	return deviceUpdateUpload(ctx, agentService, binaryData, sha256Hash)
}

// awaitAgentRestart waits up to timeout for the agent to come back after an
// upload and returns a live connection to it (showing a spinner when
// interactive). Callers pick timeout with agentRestartTimeoutForConn, from the
// connection the upload went through and the device's reported OS.
func awaitAgentRestart(ctx context.Context, reconnect func(context.Context) (*grpcclient.AgentConnection, error), timeout time.Duration, jsonOutput bool) (*grpcclient.AgentConnection, error) {
	opts := agentRestartWaitOptions{Timeout: timeout}
	if isInteractiveTerminal() && !jsonOutput {
		return runAgentConnectionSpinner(ctx, "Waiting for agent to restart...", func(spinCtx context.Context) (*grpcclient.AgentConnection, error) {
			return waitForUpdatedAgentReady(spinCtx, reconnect, opts)
		})
	}
	if !jsonOutput {
		fmt.Println(tui.InfoMessage("Waiting for agent to restart..."))
	}
	return waitForUpdatedAgentReady(ctx, reconnect, opts)
}

// reapplyBinaryAfterOSUpdate re-uploads the --binary dev agent after an OS
// update so it replaces the updated image's bundled agent. priorConn is the
// (now-stale) connection whose Host/Reconnect identifies the device; the device
// is expected to already be back online (maybeCheckOSUpdate waited for it), so
// the first reconnect resolves promptly. The upload restarts the agent, so it
// then waits once more for the re-applied dev agent to return, hash-verifies
// that the uploaded binary is what runs, and returns the version it reports.
// osName is
// forwarded to agentRestartTimeoutForConn for the restart-timeout selection; in
// practice this path is unreachable for darwin (an OS update is refused on
// Macs before reaching here), so osName is always a Linux-family value.
func reapplyBinaryAfterOSUpdate(ctx context.Context, priorConn *grpcclient.AgentConnection, osName string, binaryData []byte, sha256Hash string, jsonOutput bool) (agentVerifyResult, error) {
	conn, err := awaitAgentRestart(ctx, updatedAgentReconnectFunc(ctx, priorConn), agentRestartTimeoutForConn(priorConn, osName), jsonOutput)
	if err != nil {
		return agentVerifyResult{}, err
	}
	if conn == nil {
		return agentVerifyResult{}, errors.New("reconnected to a nil agent connection after the OS update")
	}
	nowSupervised := false
	if resp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{}); err == nil {
		if note, ok := keptAcrossOSUpdate(resp, sha256Hash); ok {
			_ = conn.Close()
			return agentVerifyResult{Version: resp.GetVersion(), Note: note}, nil
		}
		nowSupervised = resp.GetSupervision() != nil
	}

	// An unconfirmed upload is expected here too — the agent restarts as the
	// binary lands — and the verification below checks what actually runs.
	if err := uploadAgentBinary(ctx, conn.AgentService, binaryData, sha256Hash, jsonOutput); err != nil && !errors.Is(err, errAgentUpdateUnconfirmed) {
		_ = conn.Close()
		return agentVerifyResult{}, err
	}

	reconnectAfter := updatedAgentReconnectFunc(ctx, conn)
	restartTimeout := agentRestartTimeoutForConn(conn, osName)
	_ = conn.Close()
	if nowSupervised {
		// The re-applied agent is on trial, and the supervisor's verdict is
		// the outcome.
		announce := announceAgentCheck(os.Stdout)
		if jsonOutput {
			announce = func() {}
		}
		verdict, verdictConn, err := awaitAgentVerdict(ctx, nil, reconnectAfter, sha256Hash, announce)
		verdictConn.Close()
		if err != nil {
			return agentVerifyResult{}, err
		}
		return agentVerifyResult{Version: verdict.Running, HashVerified: true}, nil
	}
	readyConn, err := awaitAgentRestart(ctx, reconnectAfter, restartTimeout, jsonOutput)
	if err != nil {
		return agentVerifyResult{}, err
	}
	if readyConn == nil {
		return agentVerifyResult{}, errors.New("reconnected to a nil agent connection after the re-apply")
	}
	defer readyConn.Close()

	// Hash verification catches the failure this path exists for: the updated
	// image's bundled agent still running instead of the re-applied binary.
	return verifyAgentAfterUpdate(ctx, readyConn.AgentService, sha256Hash, "", agentVerifyWaitOptions{})
}

// errAgentUpdateUnconfirmed means the update stream died before the agent
// reported a verdict. This is NOT a failure signal: the agent restarts itself
// as soon as the committed binary lands, which can tear down the connection
// before its ack reaches us (a mid-send io.EOF is the usual symptom). Callers
// should reconnect and verify what the device now runs instead of aborting.
var errAgentUpdateUnconfirmed = errors.New("the connection was lost before the agent confirmed the update")

// agentSignaturePathEnv optionally points at a detached signature file for the
// agent binary being uploaded (e.g. an ML-DSA65 signature over the SHA256 digest
// of the agent binary). No
// signer exists yet, so this is unset in normal operation and the update
// carries an empty signature — the agent's verifier (internal/shared/sigverify)
// tolerates that until a pinned key is embedded.
// TODO(H2): once a signed-release pipeline ships, replace this env var with a
// real sidecar convention (or a signed-manifest lookup) resolved automatically
// alongside the binary, instead of requiring the caller to set it by hand.
const agentSignaturePathEnv = "WENDY_AGENT_SIGNATURE_PATH"

func deviceUpdateUpload(ctx context.Context, agentService agentpb.WendyAgentServiceClient, binaryData []byte, sha256Hash string) error {
	signature, err := readOptionalSignature(os.Getenv(agentSignaturePathEnv))
	if err != nil {
		return fmt.Errorf("reading agent signature from %s: %w", agentSignaturePathEnv, err)
	}

	stream, err := agentService.UpdateAgent(ctx)
	if err != nil {
		return fmt.Errorf("starting agent update: %w", err)
	}

	// Send errors are deliberately not returned: gRPC surfaces any broken
	// stream as a bare io.EOF from Send whatever the real cause, and the agent
	// may still have received everything (it commits and restarts, dropping
	// the transport under us). The stream's terminal status from Recv is the
	// authoritative outcome, so always drain it.
	_ = sendAgentUpdate(stream, binaryData, sha256Hash, signature)

	for {
		resp, recvErr := stream.Recv()
		if recvErr != nil {
			return agentUpdateTerminalError(recvErr)
		}
		if resp.GetUpdated() != nil {
			return nil
		}
	}
}

// sendAgentUpdate streams the binary chunks and the final update command,
// returning the first send error (used only to stop sending — the stream's
// Recv terminal status is what callers act on). signature is the (currently
// almost-always-nil) detached signature over the SHA256 digest of binaryData; see
// agentSignaturePathEnv and readOptionalSignature.
func sendAgentUpdate(stream agentpb.WendyAgentService_UpdateAgentClient, binaryData []byte, sha256Hash string, signature []byte) error {
	const chunkSize = 64 * 1024
	for offset := 0; offset < len(binaryData); offset += chunkSize {
		end := offset + chunkSize
		if end > len(binaryData) {
			end = len(binaryData)
		}

		if err := stream.Send(&agentpb.UpdateAgentRequest{
			RequestType: &agentpb.UpdateAgentRequest_Chunk_{
				Chunk: &agentpb.UpdateAgentRequest_Chunk{
					Data: binaryData[offset:end],
				},
			},
		}); err != nil {
			return err
		}
	}

	if err := stream.Send(&agentpb.UpdateAgentRequest{
		RequestType: &agentpb.UpdateAgentRequest_Control{
			Control: &agentpb.UpdateAgentRequest_ControlCommand{
				Command: &agentpb.UpdateAgentRequest_ControlCommand_Update_{
					Update: &agentpb.UpdateAgentRequest_ControlCommand_Update{
						Sha256:    sha256Hash,
						Signature: signature,
					},
				},
			},
		},
	}); err != nil {
		return err
	}

	return stream.CloseSend()
}

// errAgentUploadRefused marks a refusal that resending the same upload cannot fix.
var errAgentUploadRefused = errors.New("agent rejected the update")

// agentUpdateTerminalError maps the update stream's terminal Recv error to
// what the user is told. Transport-level drops (bare io.EOF, Unavailable,
// Canceled) carry no verdict and map to errAgentUpdateUnconfirmed; a real
// server status is surfaced with its message, with an actionable hint for the
// busy-lock FailedPrecondition: usually another OS or agent update is running,
// but an interrupted update on an older agent can leave the lock held until the
// device is rebooted.
func agentUpdateTerminalError(recvErr error) error {
	if errors.Is(recvErr, io.EOF) {
		return errAgentUpdateUnconfirmed
	}
	s, ok := status.FromError(recvErr)
	if !ok {
		return fmt.Errorf("receiving update response: %w", recvErr)
	}
	switch s.Code() {
	case codes.Unavailable, codes.Canceled:
		return fmt.Errorf("%w (%s)", errAgentUpdateUnconfirmed, s.Message())
	case codes.FailedPrecondition:
		// The agent names its own cause here, and most have nothing to do with a
		// half-applied update. Add the reboot hint only where it fits: for the
		// sysext-overlay refusal a reboot is the one action that makes it worse.
		if strings.Contains(s.Message(), "update is already in progress") {
			return fmt.Errorf("%s — another OS or agent update may still be running; wait for it to finish, then retry. "+
				"If this repeats with nothing running, reboot the device, then retry", s.Message())
		}
		switch reason, cause := agentRefusal(s); reason {
		case supervisor.RefusalCheckFailed:
			return &agentCheckRefusedError{reason: cause}
		case supervisor.RefusalUpdatesPaused:
			return &agentUpdatesPausedError{reason: s.Message()}
		}
		// A status that lost its detail on the way still reads as before.
		if reason, ok := strings.CutPrefix(s.Message(), checkRefusalPrefix); ok {
			return &agentCheckRefusedError{reason: reason}
		}
		for _, p := range agentUpdatesPausedPrefixes {
			if strings.HasPrefix(s.Message(), p) {
				return &agentUpdatesPausedError{reason: s.Message()}
			}
		}
		return errors.New(s.Message())
	default:
		// ResourceExhausted can also mean temporary load. Only the explicit
		// binary size limit is permanent. Integrity failures can be retried.
		tooLarge := s.Code() == codes.ResourceExhausted && strings.HasPrefix(s.Message(), "update stream exceeds maximum agent binary size")
		if tooLarge || s.Code() == codes.PermissionDenied || s.Code() == codes.Unimplemented {
			return fmt.Errorf("%w: %s", errAgentUploadRefused, s.Message())
		}
		return fmt.Errorf("agent rejected the update: %s", s.Message())
	}
}

// agentUpdateVerified reports whether the version an agent reports after an
// update proves the upload landed: the expected release version or anything
// newer counts. An empty expectation (--binary uploads have no release
// version) cannot be verified and is accepted.
func agentUpdateVerified(reported, expected string) bool {
	if expected == "" {
		return true
	}
	if reported == "" {
		return false
	}
	// CompareVersions ranks dev builds newest, but a device still reporting
	// a dev build after a RELEASE upload means the swap did not land — the
	// vacuous pass would hide exactly the silent no-op this check exists
	// for. A dev expectation (a workflow_dispatch publish can stamp a -dev
	// version into the manifest) legitimately produces a dev report.
	if version.IsDev(reported) && !version.IsDev(expected) {
		return false
	}
	return version.CompareVersions(reported, expected) >= 0
}

// agentVerifyWaitOptions bounds verifyAgentAfterUpdate's retry window for
// transient RPC errors on a freshly restarted agent. Zero values select the
// defaults.
type agentVerifyWaitOptions struct {
	Timeout      time.Duration
	PollInterval time.Duration
	// RequireHash refuses the version-only fallback. macOS uses this because
	// its executable digest is what proves a new process started, even
	// when two dev bundles carry the same version string.
	RequireHash bool
}

const (
	defaultAgentVerifyTimeout      = 15 * time.Second
	defaultAgentVerifyPollInterval = 2 * time.Second
)

// evaluateAgentUpdateOutcome judges what a freshly restarted agent reports
// against what the update uploaded. A reported binary hash compared to the
// uploaded one is definitive in both directions — it is what makes dev pushes
// provable, since dev builds share identical version strings. Version
// comparison is only the fallback for agents that cannot report a hash. When
// requireHash is true (macOS), an empty hash means the old process or a broken
// replacement answered and is not accepted.
func evaluateAgentUpdateOutcome(resp *agentpb.GetAgentVersionResponse, uploadedSHA256, expectedVersion string, requireHash bool) error {
	reportedHash := resp.GetBinarySha256()
	if reportedHash != "" && uploadedSHA256 != "" {
		if strings.EqualFold(reportedHash, uploadedSHA256) {
			return nil
		}
		return fmt.Errorf("the device is not running the binary that was uploaded "+
			"(running sha256 %s, uploaded %s); the update did not apply — re-run 'wendy device update'",
			reportedHash, uploadedSHA256)
	}
	if requireHash {
		return fmt.Errorf("the updated agent did not report its executable hash; restart was not verified — re-run 'wendy device update'")
	}
	if agentUpdateVerified(resp.GetVersion(), expectedVersion) {
		return nil
	}
	return fmt.Errorf("the device still reports agent %s after the update (expected %s); "+
		"the update did not apply — re-run 'wendy device update'",
		resp.GetVersion(), expectedVersion)
}

// agentVerifyResult is what verifyAgentAfterUpdate learned about the agent
// that answered. HashVerified reports whether the running binary's hash was
// actually compared and matched — callers must not claim cryptographic proof
// without it, since a hash-less pre-hash agent can pass the version fallback.
type agentVerifyResult struct {
	Version      string
	HashVerified bool
	// Note replaces the usual outcome message, e.g. when nothing needed re-applying.
	Note string
}

// verifyAgentAfterUpdate polls GetAgentVersion on the freshly restarted agent
// and returns what it reports, with evaluateAgentUpdateOutcome's verdict as
// the error. Both RPC errors AND failing verdicts are retried within the
// window: an agent can accept connections a beat before it serves, and the
// first reconnect can land on the still-alive OLD agent (it exits ~500ms
// after committing, longer on darwin), whose response would mis-verdict a
// successful update. Only the window expiring makes a verdict final.
// uploadedSHA256 and expectedVersion may each be empty when unknown.
func verifyAgentAfterUpdate(ctx context.Context, agentService agentpb.WendyAgentServiceClient, uploadedSHA256, expectedVersion string, opts agentVerifyWaitOptions) (agentVerifyResult, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = defaultAgentVerifyTimeout
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultAgentVerifyPollInterval
	}

	waitCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	var lastRPCErr, lastVerdictErr error
	for {
		resp, err := agentService.GetAgentVersion(waitCtx, &agentpb.GetAgentVersionRequest{})
		if err == nil {
			if verdict := evaluateAgentUpdateOutcome(resp, uploadedSHA256, expectedVersion, opts.RequireHash); verdict != nil {
				lastVerdictErr = verdict
			} else {
				return agentVerifyResult{
					Version:      resp.GetVersion(),
					HashVerified: uploadedSHA256 != "" && resp.GetBinarySha256() != "",
				}, nil
			}
		} else {
			lastRPCErr = err
		}
		if waitCtx.Err() != nil {
			break
		}
		if err := sleepContext(waitCtx, opts.PollInterval); err != nil {
			break
		}
	}
	if lastVerdictErr != nil {
		return agentVerifyResult{}, lastVerdictErr
	}
	return agentVerifyResult{}, fmt.Errorf("could not verify the updated agent: %w", lastRPCErr)
}

func updatedAgentReconnectFunc(ctx context.Context, previous *grpcclient.AgentConnection) func(context.Context) (*grpcclient.AgentConnection, error) {
	// A connection with a pinned Reconnect (cloud tunnel — bound to the exact
	// asset id) reconnects through it. Re-running discovery instead would
	// relaunch the interactive device picker in the middle of the restart wait
	// when the device was picked interactively (cloudDeviceConfig.DeviceName is
	// only the --device flag), and even a named lookup can misresolve while the
	// restarting device's heartbeat lapses.
	if previous != nil && previous.Reconnect != nil {
		return previous.Reconnect
	}
	if previous != nil && previous.SimulatorName != "" {
		return func(waitCtx context.Context) (*grpcclient.AgentConnection, error) {
			conn, _, err := connectSimulatorAgent(waitCtx, previous.SimulatorName, previous.Addr)
			return conn, err
		}
	}

	if cloudCfg, ok := cloudDeviceConfigFromContext(ctx); ok {
		return func(waitCtx context.Context) (*grpcclient.AgentConnection, error) {
			return connectToCloudAgent(waitCtx, cloudCfg.CloudGRPC, cloudCfg.DeviceName, cloudCfg.BrokerURL)
		}
	}

	if addr, hostname, err := resolveDeviceAddress(); err == nil {
		return func(waitCtx context.Context) (*grpcclient.AgentConnection, error) {
			return connectResolvedAgentWithProvisionedHint(waitCtx, hostname, addr, deferProvisionedMTLSCheck(waitCtx, addr))
		}
	}

	if previous != nil && previous.Host != "" {
		addr := previous.Addr
		if addr == "" {
			addr = hostPort(previous.Host, defaultAgentPort)
		}
		return func(waitCtx context.Context) (*grpcclient.AgentConnection, error) {
			return connectResolvedAgentWithProvisionedHint(waitCtx, previous.Host, addr, func() bool { return false })
		}
	}

	return func(waitCtx context.Context) (*grpcclient.AgentConnection, error) {
		return connectToAgent(waitCtx,
			ExcludeProviders("local", "docker", "wendy-lite"),
			SuppressUpdateCheck(),
			SuppressProvisioningHint(),
			NonInteractive(),
		)
	}
}

func waitForUpdatedAgentReady(ctx context.Context, reconnect func(context.Context) (*grpcclient.AgentConnection, error), opts agentRestartWaitOptions) (*grpcclient.AgentConnection, error) {
	if opts.InitialDelay <= 0 {
		opts.InitialDelay = defaultAgentRestartInitialDelay
	}
	if opts.Timeout <= 0 {
		opts.Timeout = defaultAgentRestartTimeout
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultAgentRestartPollInterval
	}

	if err := sleepContext(ctx, opts.InitialDelay); err != nil {
		return nil, err
	}

	waitCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	var lastErr error
	for {
		conn, err := reconnect(waitCtx)
		if err == nil {
			return conn, nil
		}
		lastErr = err

		if waitCtx.Err() != nil {
			break
		}
		if err := sleepContext(waitCtx, opts.PollInterval); err != nil {
			break
		}
	}

	if lastErr != nil {
		return nil, fmt.Errorf("agent did not become reachable after update: %w", lastErr)
	}
	return nil, fmt.Errorf("agent did not become reachable after update: %w", waitCtx.Err())
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
