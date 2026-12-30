package mcp

import (
	"context"
	"fmt"
	"io/fs"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/onboarding"
)

// Services supplies the host operations used by the local and relay MCP catalogs.
// The host owns device policy and the immutable resource bundle. Each server owns
// its own connections, credentials and pending sign-in.
type Services struct {
	Resources             fs.FS
	Connect               ConnectFunc
	WiFiSetup             WiFiSetupConnectFunc
	TransientConnectError func(error) bool
	RenewLogin            func(context.Context, config.CertificateInfo) error
	DiscoverLAN           func(context.Context, time.Duration) ([]models.LANDevice, error)
	USBSetupNotice        func() string
	StartLogin            LoginStarter
	Installation          onboarding.Backend
	Simulator             SimulatorBackend
	Project               ProjectBackend
}

// CheckLocalRealm checks the current login before starting a local server.
// Cloud tools check the session again at call time, including when a login
// was ambiguous or unavailable at startup. Relay hosts check their bound login.
func CheckLocalRealm(cfg *config.Config) error {
	if auth, err := config.ResolveAuth(cfg, "", nil); err == nil {
		return RealmAllowsMCP(auth)
	}
	return nil
}

// Server builds a long-lived server. Pass nil for startup to require a readable
// profile on every cloud operation. CLI-only behaviors such as subprocess launch
// and startup target selection are set by the caller before serving.
func (h Services) Server(startup *config.Config, groups []string) (*Server, error) {
	s := NewServer(startup, h.Connect, h.Resources)
	s.SetCloudProfile(config.Load, cloudaccess.EnsureCloudAccessToken)
	s.SetWiFiSetupConnect(h.WiFiSetup)
	s.SetTransientConnectError(h.TransientConnectError)
	s.SetLoginRenewer(h.RenewLogin)
	if err := s.SetToolGroups(groups); err != nil {
		return nil, err
	}
	s.SetInstallationBackend(h.Installation)
	s.SetSimulatorBackend(h.Simulator)
	s.SetProjectBackend(h.Project)
	if h.DiscoverLAN != nil {
		s.SetLANDiscoverer(h.DiscoverLAN)
	}
	s.SetLoginStarter(h.StartLogin)
	s.SetUSBSetupNotice(h.USBSetupNotice)
	return s, nil
}

// Embedded starts the full in-process catalog without keeping a fallback copy
// of the host's credentials. Close it before releasing the host device session.
func (h Services) Embedded(ctx context.Context) (*server.MCPServer, func(), error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, fmt.Errorf("loading config: %w", err)
	}
	if err := CheckLocalRealm(cfg); err != nil {
		return nil, nil, err
	}
	s, err := h.Server(cfg, []string{"all"})
	if err != nil {
		return nil, nil, err
	}
	return s.Embedded(ctx)
}
