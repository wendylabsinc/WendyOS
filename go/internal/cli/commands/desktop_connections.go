package commands

import (
	"context"

	"fmt"
	"os"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
)

// A foreground account generation owns channels. Keys include the credential
// snapshot and verified target identity, so LAN and Cloud can share a channel
// without sharing trust between accounts, renewed credentials, or devices.
func desktopSessionConnection(ctx context.Context, auth *config.AuthConfig, target string, dial func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	return desktopSessionConnect(ctx, auth, target, nil, dial)
}

// desktopSessionFreshConnection replaces stale, the channel being recovered.
func desktopSessionFreshConnection(ctx context.Context, auth *config.AuthConfig, target string, stale *grpcclient.AgentConnection, dial func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	return desktopSessionConnect(ctx, auth, target, stale, dial)
}

func desktopSessionConnect(ctx context.Context, auth *config.AuthConfig, target string, stale *grpcclient.AgentConnection, dial func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	g, ok := ctx.Value(tunnelContextKey{}).(*tunnelGeneration)
	if !ok {
		return dial(ctx)
	}
	g.mu.Lock()
	closed := g.closed
	g.mu.Unlock()
	if closed {
		return nil, context.Canceled
	}
	return g.devices.Connect(ctx, auth, target, stale, dial)
}

func desktopRememberCloudTarget(ctx context.Context, auth *config.AuthConfig, asset cloudDiscoveryDevice, identity string) {
	g, ok := ctx.Value(tunnelContextKey{}).(*tunnelGeneration)
	if !ok {
		return
	}
	selector, err := cloudDiscoverySelector(auth, asset)
	if err != nil {
		return
	}
	g.devices.Remember(auth, selector, identity)
}

// A selector resolved in this account generation can reuse its authenticated
// channel even when Cloud's roster is temporarily unavailable. Never infer its
// PKI identity from the asset UUID: Cloud can bind it to a different device name.
func desktopExistingCloudConnection(ctx context.Context, auth *config.AuthConfig, selector string) (*grpcclient.AgentConnection, error) {
	g, ok := ctx.Value(tunnelContextKey{}).(*tunnelGeneration)
	if !ok || cloudTunnelOnly(ctx) {
		// A shared channel may be on the LAN, without a TCP tunnel transport.
		return nil, nil
	}
	g.mu.Lock()
	closed := g.closed
	g.mu.Unlock()
	if closed {
		return nil, context.Canceled
	}
	return g.devices.Lookup(ctx, auth, selector)
}

// Older saved camera rows omitted the advertised mTLS flag. A trusted saved
// identity still requires mTLS and can use the same native connection pool.
func desktopPinnedLAN(ctx context.Context, selector string) bool {
	if _, native := ctx.Value(tunnelContextKey{}).(*tunnelGeneration); !native {
		return false
	}
	if strings.Contains(selector, "://") || strings.HasPrefix(selector, "mesh:") || strings.HasPrefix(selector, "vm:") || strings.HasPrefix(selector, "wendy-lite:") {
		return false
	}
	target := newDialTarget(pinKeyForAddr(mcpStartupAddress(selector)), selector)
	return target.pinned()
}

var desktopLocalCandidates = localCloudCandidates
var desktopLocalDial = dialDesktopLocal
var desktopCloudDial func(context.Context, *config.AuthConfig, cloudDiscoveryDevice, string) (*grpcclient.AgentConnection, error)

func cloudTunnelDial() func(context.Context, *config.AuthConfig, cloudDiscoveryDevice, string) (*grpcclient.AgentConnection, error) {
	if desktopCloudDial != nil {
		return desktopCloudDial
	}
	return connectCloudDiscoveryTransport
}

// Restart recovery explicitly requests a fresh channel. Keep the Cloud target
// identity even when the original route was LAN; a DHCP address is not identity.
func desktopReconnectableCloudConnection(ctx context.Context, auth *config.AuthConfig, asset cloudDiscoveryDevice, brokerURL string) (*grpcclient.AgentConnection, error) {
	conn, err := connectCloudDevicePreferLAN(ctx, auth, asset, brokerURL)
	if err != nil {
		return nil, err
	}
	conn.Reconnect = func(next context.Context) (*grpcclient.AgentConnection, error) {
		next = carryTunnelSession(next, ctx)
		return desktopSessionFreshConnection(next, auth, cloudDiscoveryIdentity(auth, asset).IdentityKey(), conn, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
			return desktopReconnectableCloudConnection(ctx, auth, asset, brokerURL)
		})
	}
	return conn, nil
}

// cloudLANBudget bounds the authenticated LAN attempt. A stale local sighting
// must not turn a remote open into a long timeout.
const cloudLANBudget = agentroute.LANBudget

// The LAN attempt runs alone for this head start and then races the Cloud
// tunnel. A device on the local network normally authenticates within it.
// Cloud's ip_address for a remote device is usually a private address that
// silently drops SYNs, so the tunnel must not wait out cloudLANBudget.
var cloudTunnelHeadStart = agentroute.HeadStart

func connectCloudDevicePreferLAN(ctx context.Context, auth *config.AuthConfig, asset cloudDiscoveryDevice, brokerURL string) (conn *grpcclient.AgentConnection, err error) {
	expected := cloudDiscoveryIdentity(auth, asset)
	_, native := ctx.Value(tunnelContextKey{}).(*tunnelGeneration)
	conn, err = agentroute.PreferLocal(ctx, cloudLANBudget, cloudTunnelHeadStart, native,
		func(localCtx context.Context) *grpcclient.AgentConnection {
			candidates := desktopLocalCandidates(localCtx, asset, expected)
			if os.Getenv("WENDY_TLS_DEBUG") != "" {
				fmt.Fprintf(terminaloutput.Stderr, "[tls-debug] LAN candidates for %s: %v\n", expected.IdentityKey(), candidates)
			}
			return raceDesktopLocal(localCtx, candidates, auth.Certificates[0], expected)
		}, func(ctx context.Context) (*grpcclient.AgentConnection, error) {
			cliLogln("Connecting to %s via cloud tunnel...", asset.GetName())
			return cloudTunnelDial()(ctx, auth, asset, brokerURL)
		}, func(local *grpcclient.AgentConnection) {
			local.Reconnect = func(next context.Context) (*grpcclient.AgentConnection, error) {
				return asset.reconnect(carryTunnelSession(next, ctx), auth, brokerURL)
			}
			cliLogln("Connected to %s via LAN (%s).", asset.GetName(), local.Addr)
		})
	return conn, err
}

const desktopLocalCandidateLimit = agentroute.CandidateLimit

func raceDesktopLocal(ctx context.Context, candidates []string, cert config.CertificateInfo, expected certs.WendyIdentity) *grpcclient.AgentConnection {
	dial := desktopLocalDial
	return agentroute.RaceLocal(ctx, candidates, func(ctx context.Context, address string) (*grpcclient.AgentConnection, error) {
		conn, err := dial(ctx, address, cert, expected)
		if err != nil && os.Getenv("WENDY_TLS_DEBUG") != "" {
			fmt.Fprintf(terminaloutput.Stderr, "[tls-debug] LAN candidate %s: %v\n", address, err)
		}
		return conn, err
	})
}

func dialDesktopLocal(ctx context.Context, address string, cert config.CertificateInfo, expected certs.WendyIdentity) (*grpcclient.AgentConnection, error) {
	conn, err := grpcclient.ConnectWithTLSExpecting(ctx, address, &cert, openPinStore(), &expected)
	if err != nil {
		return nil, err
	}
	err = agentroute.Probe(ctx, conn)
	if err != nil {
		conn.Close()
		return nil, err
	}

	return conn, nil
}

// Discovery names and IPs are routing hints only. Every attempted address must
// prove the exact Cloud-selected identity over mTLS, including PKI name bindings.
func localCloudCandidates(ctx context.Context, asset cloudDiscoveryDevice, expected certs.WendyIdentity) []string {
	var addresses []string
	add := func(ip string, port int, iface string) {
		for _, address := range agentroute.Addresses(ip, port, iface, discovery.OnLink, agentroute.Interface) {
			if len(addresses) >= desktopLocalCandidateLimit {
				return
			}
			duplicate := false
			for _, existing := range addresses {
				if existing == address {
					duplicate = true
					break
				}
			}
			if !duplicate {
				addresses = append(addresses, address)
			}
		}
	}
	matches := func(id, name, hostname string) bool {
		return id == expected.IdentityKey() || id == expected.EntityID || id == asset.key ||
			(name != "" && name == asset.GetName()) ||
			(hostname != "" && strings.TrimSuffix(strings.TrimSuffix(hostname, "."), ".local") == expected.EntityID)
	}
	addDevice := func(d models.LANDevice) {
		if d.IsMTLS && (matches(d.ID, d.DisplayName, d.Hostname) || matches(models.CanonicalDevicePrincipal(d.PrincipalURI), d.DisplayName, d.Hostname)) {
			add(d.IPAddress, d.Port, d.NetworkInterface)
		}
	}
	// Reserve room for the Cloud hint before cached aliases fill the bounded list.
	add(asset.GetIpAddress(), 0, "")
	if cache, err := discoverycache.Load(); err == nil {
		for _, e := range cache.Fresh(time.Now()) {
			if e.MTLS && matches(e.ID, e.DisplayName, e.Hostname) {
				add(e.IP, e.Port, e.InterfaceName)
			}
		}
	}
	browse, browsing := ctx.Value(cloudLANBrowseKey{}).(*cloudLANBrowse)
	if len(addresses) != 0 {
		// The hint and cache can be stale after a DHCP change. Add what the
		// parallel browse has already seen, without waiting for more.
		if browsing {
			browse.seen(addDevice)
		}
		return addresses
	}
	if browsing {
		browse.visit(ctx, func(d models.LANDevice) bool {
			addDevice(d)
			return len(addresses) != 0
		})
		return addresses
	}
	// On a cold launch the background browse may not have populated the cache.
	browseCtx, cancel := context.WithTimeout(ctx, cloudLANBrowseTimeout)
	defer cancel()
	for event := range cloudLANStream(browseCtx, discovery.StreamOptions{UseCache: true}) {
		if event.Kind != discovery.LANFound && event.Kind != discovery.LANUpdated {
			continue
		}
		addDevice(event.Device)
		if len(addresses) != 0 {
			return addresses
		}
	}
	return addresses
}
