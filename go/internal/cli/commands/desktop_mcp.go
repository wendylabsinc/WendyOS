package commands

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/assets"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	wendymcp "github.com/wendylabsinc/wendy/go/internal/shared/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectload"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectrun"
	"github.com/wendylabsinc/wendy/go/project/validation"
)

// MCPServices applies command selection, registry feedback and install worker policy to the shared MCP catalog.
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
		StartLogin:     wendymcp.StartLogin,
		Installation:   installationJobBackend(),
		Simulator:      simulatorBackend(),
		Project:        wendymcp.ProjectBackend{Run: projectrun.Runner{Connect: connectMCPDevice}.Run, Validate: validation.Check, WaitReadyUnsupported: projectload.WaitReadyUnsupported},
	}
}
