// Package meshconnect opens authenticated Wendy Net agents and Lite endpoints.
package meshconnect

import (
	"context"
	"errors"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshstatus"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

// Connector allows a process to bind its own broker and LAN sockets.
type Connector struct {
	Describe   func(context.Context, string) (sessionbroker.OperatorTargetInfo, error)
	Connect    func(context.Context, string) (*grpcclient.AgentConnection, error)
	Candidates func(meshid.Device) []string
	Local      func(context.Context, string, config.CertificateInfo, certs.WendyIdentity) (*grpcclient.AgentConnection, error)
}

// Default resolves mesh identities through the local operator broker.
func Default() Connector {
	return Connector{
		Describe:   sessionbroker.DescribeOperatorTarget,
		Connect:    sessionbroker.ConnectOperator,
		Candidates: CachedLocalCandidates,
		Local:      agentroute.DialLocal,
	}
}

// Target resolves a canonical mesh selector through its signed directory.
// A Lite endpoint is only a description until its authenticated channel opens.
func Target(ctx context.Context, selector string) (*agentroute.Selection, error) {
	return Default().Target(ctx, selector)
}

// Target uses the platform and identity from the signed directory.
func (c Connector) Target(ctx context.Context, selector string) (*agentroute.Selection, error) {
	if _, matched, err := sessionbroker.ParseMeshSelector(selector); err != nil || !matched {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("invalid mesh device selector")
	}
	info, err := c.Describe(ctx, selector)
	if err != nil {
		return nil, err
	}
	route := &agentroute.Selection{Selector: selector, PinKey: selector}
	if info.Platform == "Lite" {
		external, err := meshstatus.LiteDevice(info)
		if err != nil {
			return nil, err
		}
		route.Lite = &external
	} else {
		route.Agent, err = c.Agent(ctx, selector)
		if err != nil {
			return nil, err
		}
	}
	return route, nil
}

// Agent connects to a WendyOS agent while preserving mesh auxiliary routes.
func Agent(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return Default().Agent(ctx, selector)
}

// Agent keeps the canonical mesh selection and its authenticated app and registry routes.
// Only native agent RPCs may take a verified LAN shortcut. CLI selections and
// VPN flows retain the original mesh connection unchanged.
func (c Connector) Agent(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	if _, native := tunnelsession.FromContext(ctx); !native || tunnelsession.TunnelOnly(ctx) {
		return c.Connect(ctx, selector)
	}
	device, matched, err := sessionbroker.ParseMeshSelector(selector)
	if err != nil || !matched {
		return nil, errors.New("invalid mesh device selector")
	}
	auth, err := selectedAccount()
	if err != nil {
		return nil, err
	}
	operator, err := meshid.PeerFromPrincipal(auth.Certificates[0].PrincipalURI)
	if err != nil || !operator.IsOperator() || operator.Tenant() != device.Tenant() {
		return nil, errors.New("selected mesh device and sign-in profile belong to different organizations")
	}
	// This namespace keeps mesh auxiliary capabilities separate from ordinary
	// LAN/Cloud pool entries for the same device identity.
	target := "mesh-agent:" + selector
	key, err := agentroute.ConnectionKey(auth, target)
	if err != nil {
		return nil, err
	}
	return tunnelsession.Connect(ctx, auth, target, nil, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
		return c.dial(ctx, selector, device, auth, target, key)
	})
}

func selectedAccount() (*config.AuthConfig, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	auth, err := config.ResolveAuth(cfg, "", nil)
	if err != nil {
		return nil, err
	}
	if len(auth.Certificates) == 0 {
		return nil, errors.New("the selected sign-in profile has no mesh certificate")
	}
	return auth, nil
}

func checkScope(ctx context.Context, target, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if g, ok := tunnelsession.FromContext(ctx); ok {
		if g.Closed() {
			return context.Canceled
		}
	}
	auth, err := selectedAccount()
	if err != nil {
		return err
	}
	current, err := agentroute.ConnectionKey(auth, target)
	if err != nil {
		return err
	}
	if current != key {
		return errors.New("selected sign-in profile or mesh certificate changed; reconnect to the device")
	}
	return nil
}

func (c Connector) dial(ctx context.Context, selector string, device meshid.Device, auth *config.AuthConfig, target, key string) (_ *grpcclient.AgentConnection, err error) {
	if err = checkScope(ctx, target, key); err != nil {
		return nil, err
	}
	mesh, err := c.Connect(ctx, selector)
	if err != nil {
		if mesh != nil {
			mesh.Close()
		}
		return nil, err
	}
	result := mesh
	defer func() {
		if err != nil {
			result.Close()
		}
	}()
	if mesh == nil || mesh.CertInfo == nil || *mesh.CertInfo != auth.Certificates[0] || mesh.OperatorMeshTarget != device {
		return nil, errors.New("mesh connection did not retain the selected device and certificate")
	}
	if err = checkScope(ctx, target, key); err != nil {
		return nil, err
	}
	expected, err := certs.ParseDevicePrincipal(device.Principal())
	if err != nil {
		return nil, err
	}
	// A stale DHCP hint cannot hold a usable mesh connection for longer than
	// the same bounded local-authentication budget used by Cloud selection.
	localCtx, cancel := context.WithTimeout(ctx, agentroute.LANBudget)
	local := agentroute.RaceLocal(localCtx, c.Candidates(device), func(ctx context.Context, address string) (*grpcclient.AgentConnection, error) {
		return c.Local(ctx, address, *mesh.CertInfo, expected)
	})
	cancel()
	if local != nil {
		local.OperatorMeshTarget = device
		local.AppDialer = mesh.AppDialer
		local.RegistryDialer = mesh.RegistryDialer
		local.AddCloser(mesh)
		result = local
	}
	if err = checkScope(ctx, target, key); err != nil {
		return nil, err
	}
	result.Reconnect = func(next context.Context) (*grpcclient.AgentConnection, error) {
		next = tunnelsession.Carry(next, ctx)
		if err := checkScope(next, target, key); err != nil {
			return nil, err
		}
		return tunnelsession.Connect(next, auth, target, result, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
			return c.dial(ctx, selector, device, auth, target, key)
		})
	}
	return result, nil
}

// CachedLocalCandidates treats cached addresses as routing hints. Exclude display names, arbitrary
// hostnames, or a first-hop mesh address as the selected device's LAN address.
func CachedLocalCandidates(device meshid.Device) []string {
	cache, err := discoverycache.Load()
	if err != nil {
		return nil
	}
	addresses := []string{}
	seen := map[string]bool{}
	for _, entry := range cache.Fresh(time.Now()) {
		if !entry.MTLS || (entry.ID != device.UUID().String() && entry.ID != device.Principal()) {
			continue
		}
		for _, address := range agentroute.Addresses(entry.IP, entry.Port, entry.InterfaceName, discovery.OnLink, agentroute.Interface) {
			if !seen[address] {
				seen[address] = true
				addresses = append(addresses, address)
				if len(addresses) == agentroute.CandidateLimit {
					return addresses
				}
			}
		}
	}
	return addresses
}
