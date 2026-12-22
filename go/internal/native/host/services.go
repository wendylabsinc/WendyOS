// Package host composes native products from shared services. Each embedded
// server owns its sessions and uses the same transport policy as the host.
package host

import (
	"context"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/assets"
	"github.com/wendylabsinc/wendy/go/internal/shared/browserlogin"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudroster"
	"github.com/wendylabsinc/wendy/go/internal/shared/deviceconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/installjobs"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	wendymcp "github.com/wendylabsinc/wendy/go/internal/shared/mcp"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/nearby"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectload"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectrun"
	"github.com/wendylabsinc/wendy/go/internal/shared/usbsetup"
	"github.com/wendylabsinc/wendy/go/project/validation"
)

// Services uses the existing saved-account, TLS and device-selection policy.
type Services struct{}

func (Services) Nearby(ctx context.Context) ([]discovery.Target, error) {
	return transport().Nearby(ctx)
}

func (Services) Cloud(ctx context.Context) ([]discovery.Target, error) {
	return cloudroster.Online(ctx)
}

func (Services) Login(ctx context.Context, development bool, open func(string)) (browserlogin.Selection, error) {
	return browserlogin.Native(ctx, development, open)
}

func (Services) EmbeddedMCP(ctx context.Context) (*server.MCPServer, func(), error) {
	return embeddedServices().Embedded(ctx)
}

func embeddedServices() wendymcp.Services {
	t := transport()
	return wendymcp.Services{
		Resources: assets.FS,
		Connect:   t.MCPDevice, WiFiSetup: t.MCPWiFiDevice,
		TransientConnectError: deviceconnect.TransientConnectError,
		RenewLogin:            wendymcp.RenewConnectionLogin, StartLogin: wendymcp.StartLogin,
		DiscoverLAN: func(ctx context.Context, timeout time.Duration) ([]models.LANDevice, error) {
			vms := nearby.Simulators{Ask: t.Probes.SimulatorHostname}
			return discovery.CollectLAN(ctx, nearby.LANOptions(t.Probes.Agent, vms.SimulatorFilter(ctx)), timeout)
		},
		USBSetupNotice: usbsetup.PendingNotice,
		Installation:   installjobs.Backend(t.MCPDevice),
		Simulator:      simulatorBackend(),
		Project:        wendymcp.ProjectBackend{Run: projectrun.Runner{Connect: t.MCPDevice}.Run, Validate: validation.Check, WaitReadyUnsupported: projectload.WaitReadyUnsupported},
	}
}

func (Services) ConnectTarget(ctx context.Context, selector string) (*grpcclient.AgentConnection, *liteclient.WendyLiteClient, error) {
	return transport().ConnectTarget(ctx, selector)
}

func (Services) ConnectSecureLAN(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return transport().ConnectSecureLAN(ctx, selector)
}

func (Services) ConnectTunnel(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return transport().ConnectTunnel(ctx, selector)
}

func (Services) RecordingConnect(ctx context.Context, selector string, secure bool) (*grpcclient.AgentConnection, error) {
	return transport().RecordingConnect(ctx, selector, secure)
}
