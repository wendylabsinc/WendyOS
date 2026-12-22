// Package deviceconnect coordinates native device selection. Callers supply
// transports, never presentation callbacks or a terminal device picker.
package deviceconnect

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicename"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/nearby"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
	"github.com/wendylabsinc/wendy/go/internal/shared/privatealias"
	"github.com/wendylabsinc/wendy/go/internal/shared/savedaccount"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// Transport selects exactly one agent or Lite connection. An agent handle must
// be closed by the caller even when the underlying channel is pooled.
type Transport struct {
	// SetupDialer supplies the same pin store and LAN resolver used for normal
	// connections. If nil, setup uses the standard noninteractive dialer.
	SetupDialer        *agentdial.Dialer
	Probes             nearby.Probes
	Pinned             func(address string) (bool, error)
	DialEnrolled       func(context.Context, string, *config.AuthConfig) (*grpcclient.AgentConnection, error)
	DialNamed          func(context.Context, string) (*grpcclient.AgentConnection, *models.ExternalDevice, bool, error)
	DialDirect         func(context.Context, string) (*grpcclient.AgentConnection, error)
	DialLite           func(context.Context, models.ExternalDevice) (*liteclient.WendyLiteClient, error)
	DialRecording      func(context.Context, *config.AuthConfig, string) (*grpcclient.AgentConnection, error)
	PrepareCertificate func(context.Context, *config.AuthConfig) error
}

// Nearby collects discoverable LAN, USB, mesh and Lite targets.
func (t Transport) Nearby(ctx context.Context) ([]discovery.Target, error) {
	return t.Probes.Collect(ctx)
}

// Address adds the default port only to direct hostnames and IPs. In particular,
// malformed selectors must reach their own parser instead of being sent to DNS.
func Address(address string) string {
	if _, matched, _ := privatealias.Parse(address); matched {
		return address
	}
	if _, matched, _ := sessionbroker.ParseMeshSelector(address); matched {
		return address
	}
	if _, matched, _ := cloudsession.ParseSelector(address); matched {
		return address
	}
	if _, matched, err := pintarget.SimulatorName(address); matched || err != nil {
		return address
	}
	if _, _, err := net.SplitHostPort(address); err == nil {
		return address
	}
	if addr, err := netip.ParseAddr(address); err == nil && addr.Is6() {
		return fmt.Sprintf("[%s]:%d", address, vm.DefaultAgentPort)
	}
	return fmt.Sprintf("%s:%d", address, vm.DefaultAgentPort)
}

// Socket handles the explicit on-device container override before discovery.
func Socket(ctx context.Context) (*grpcclient.AgentConnection, bool, error) {
	sock := os.Getenv("WENDY_AGENT_SOCKET")
	if sock == "" {
		return nil, false, nil
	}
	conn, err := grpcclient.ConnectUnix(ctx, sock)
	return conn, true, err
}

// ConnectTarget keeps Lite selections on their authenticated WendyCom transport.
func (t Transport) ConnectTarget(ctx context.Context, selector string) (*grpcclient.AgentConnection, *liteclient.WendyLiteClient, error) {
	return t.connect(ctx, selector, true)
}

func (t Transport) connect(ctx context.Context, selector string, allowLite bool) (*grpcclient.AgentConnection, *liteclient.WendyLiteClient, error) {
	if strings.TrimSpace(selector) == "" {
		return nil, nil, errors.New("choose a device")
	}
	if conn, ok, err := Socket(ctx); ok {
		return conn, nil, err
	}
	address := Address(selector)
	if _, native := tunnelsession.FromContext(ctx); native && !strings.Contains(selector, "://") && !strings.HasPrefix(selector, "mesh:") && !strings.HasPrefix(selector, "vm:") && !strings.HasPrefix(selector, "wendy-lite:") {
		pinned, err := t.Pinned(address)
		if err != nil {
			return nil, nil, err
		}
		if pinned {
			conn, err := t.ConnectSecureLAN(ctx, address)
			return conn, nil, err
		}
	}
	conn, external, matched, err := t.DialNamed(ctx, selector)
	if err != nil || conn != nil {
		return conn, nil, err
	}
	if !matched && allowLite && strings.HasPrefix(selector, "wendy-lite:") {
		devices, err := discovery.DiscoverLite(ctx)
		if err != nil {
			return nil, nil, err
		}
		for i := range devices {
			if devices[i].ID == selector {
				external = &devices[i]
				break
			}
		}
		if external == nil {
			return nil, nil, errors.New("Wendy Lite device was not found; refresh nearby devices and try again")
		}
		matched = true
	}
	if matched {
		if external == nil {
			return nil, nil, errors.New("selected device has no supported transport")
		}
		if !allowLite {
			return nil, nil, fmt.Errorf("%s is a Wendy Lite device; this connection needs a WendyOS agent", external.DisplayName)
		}
		lite, err := t.DialLite(ctx, *external)
		return nil, lite, err
	}
	// An all-digit name can resolve to a different host, e.g. 283 -> 0.0.1.27.
	if _, numeric := devicename.NumericHost(selector); numeric {
		return nil, nil, ErrNumericDevice
	}
	conn, err = t.DialDirect(ctx, address)
	return conn, nil, err
}

// ConnectAgent restricts the target to WendyOS without dialing a Lite link.
func (t Transport) ConnectAgent(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	conn, _, err := t.connect(ctx, selector, false)
	return conn, err
}

// ConnectTunnel keeps VPN and app probes on the device's TCP-capable tunnel.
// They must never borrow a pooled LAN channel even when the selector is known.
func (t Transport) ConnectTunnel(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	return t.ConnectAgent(tunnelsession.RequireTunnel(ctx), selector)
}

// RecordingConnect uses only the current account. An inventory scan cannot
// select a different login just because an old selector names the same tenant.
func (t Transport) RecordingConnect(ctx context.Context, selector string, secureLAN bool) (*grpcclient.AgentConnection, error) {
	if _, simulator, err := pintarget.SimulatorName(selector); simulator || err != nil {
		return nil, errors.New("choose a reachable WendyOS device")
	}
	if secureLAN {
		return t.ConnectSecureLAN(ctx, selector)
	}
	target, cloud, err := cloudsession.ParseSelector(selector)
	if err != nil {
		return nil, err
	}
	if !cloud {
		return t.ConnectAgent(ctx, selector)
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	auth, err := config.ResolveAuth(cfg, "", nil)
	if err != nil {
		return nil, err
	}
	return agentroute.Recording(ctx, auth, target, tunnelsession.Existing, t.DialRecording)
}

// ConnectSecureLAN renews only the selected account before dialing an enrolled
// agent. An advertisement can require TLS, but cannot override a saved pin.
func (t Transport) ConnectSecureLAN(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	prepare := t.PrepareCertificate
	if prepare == nil {
		prepare = cloudaccess.PrepareDefaultCloudCertificate
	}
	auth, err := agentroute.EnrolledAccount(ctx, cfg, func(auth *config.AuthConfig) bool { return savedaccount.Describe(*auth).State == 1 }, prepare)
	if err != nil {
		return nil, err
	}
	return t.DialEnrolled(ctx, selector, auth)
}
