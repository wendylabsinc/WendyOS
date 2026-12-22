package commands

import (
	"context"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/assets"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	wendymcp "github.com/wendylabsinc/wendy/go/internal/shared/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// MCPServices binds the device and project operations shared by command and native hosts.
func MCPServices() wendymcp.Services {
	return wendymcp.Services{
		Resources:             assets.FS,
		Connect:               connectMCPDevice,
		WiFiSetup:             connectMCPWiFiDevice,
		TransientConnectError: isTransientDeviceConnectError,
		RenewLogin:            renewConnectionLogin,
		DiscoverLAN: func(ctx context.Context, timeout time.Duration) ([]models.LANDevice, error) {
			return discovery.CollectLAN(ctx, cliLANStreamOptions(ctx), timeout)
		},
		USBSetupNotice: pendingUSBSetupNotice,
		StartLogin:     mcpLoginStarter,
		Installation:   installationJobBackend(),
		Simulator:      simulatorBackend(),
		Project:        wendymcp.ProjectBackend{Run: runMCPProject, Validate: validateMCPProject, WaitReadyUnsupported: waitReadyUnsupportedForMCP},
	}
}

// DesktopEmbeddedMCP connects a native host to the in-process tool catalog.
func DesktopEmbeddedMCP(ctx context.Context) (*server.MCPServer, func(), error) {
	return MCPServices().Embedded(ctx)
}
