package lanprobe

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Probe looks up version metadata without accepting a different identity
// when a candidate fails. Its zero value uses the noninteractive transports.
type Probe struct {
	Mesh    func(context.Context, string) (*grpcclient.AgentConnection, error)
	Address func(context.Context, string, string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error)
	Budget  func() time.Duration
	Failure func(models.LANDevice, error) *models.ProbeFailure
}

// VersionAt returns only the identity observed on a verified TLS handshake.
func VersionAt(ctx context.Context, address, pinKey string, dial func(context.Context, string, string, ...string) (*grpcclient.AgentConnection, error, error)) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
	conn, mtlsErr, err := dial(ctx, address, pinKey)
	if err != nil {
		return false, nil, certs.WendyIdentity{}, errors.Join(err, mtlsErr)
	}
	defer conn.Close()

	// A local-key connection to a Closed device is TLS but not the cloud
	// mTLS this flag stands for (a Provisioned row, its mTLS port advertised):
	// a Closed device advertises its plaintext port.
	cloudMTLS := conn.IsMTLS && !conn.IsLocalOperator
	resp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		return cloudMTLS, resp, certs.WendyIdentity{}, errors.Join(mtlsErr, err)
	}
	// Normalised as discovery normalises an advertised principal, so the two
	// compare as equal strings.
	var proved certs.WendyIdentity
	if observed, ok := conn.ObservedServerIdentity(); ok {
		if device, err := meshid.DeviceFromPrincipal(observed.Principal); err == nil {
			proved = certs.WendyIdentity{Principal: device.Principal(), TenantUUID: device.Tenant().String()}
		}
	}
	return cloudMTLS, resp, proved, nil
}

// IdentityFailure identifies errors that must stop address fallback.
func IdentityFailure(err error) bool {
	var identity *certs.IdentityMismatchError
	var pin certs.BlockingPinError
	return errors.Is(err, agentdial.ErrDeviceIdentityRefused) || errors.As(err, &identity) || errors.As(err, &pin)
}

func (p Probe) budget() time.Duration {
	if p.Budget != nil {
		return p.Budget()
	}
	return agentdial.LanAddressProbeBudget(len(agentdial.LoadAllCerts()))
}

func (p Probe) address(ctx context.Context, addr, key string) (bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
	if p.Address != nil {
		return p.Address(ctx, addr, key)
	}
	if key == "" {
		key = agentdial.PinKeyForAddr(addr)
	}
	return VersionAt(ctx, addr, key, agentdial.ConnectKeyed)
}

// AgentVersion tries the discovered LAN addresses in order and
// returns the first one that answers GetAgentVersion, along with whether that
// connection used mTLS and the device identity its handshake verified.
func (p Probe) AgentVersion(ctx context.Context, dev models.LANDevice) (string, bool, *agentpb.GetAgentVersionResponse, certs.WendyIdentity, error) {
	if dev.Mesh {
		// Never send mesh ULAs through the host network or probe another identity.
		mesh := p.Mesh
		if mesh == nil {
			mesh = meshAgent
		}
		conn, err := mesh(ctx, dev.Hostname)
		if err != nil {
			return "", false, nil, certs.WendyIdentity{}, err
		}
		defer conn.Close()
		version, ok := conn.CachedAgentVersion()
		if !ok {
			version, err = conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
			if err != nil {
				return "", false, nil, certs.WendyIdentity{}, err
			}
			conn.CacheAgentVersion(version)
		}
		return dev.Hostname, true, version, certs.WendyIdentity{}, nil
	}

	// connectWithAutoTLSDiagnostics tries every stored org cert in turn, so the
	// per-address budget must cover all of them — otherwise a device whose org
	// isn't the user's first cert is cancelled before its cert is reached, even
	// though `wendy device info` (uncapped context) connects to it fine.
	budget := p.budget()
	var probeErrors []error
	for _, address := range AgentAddresses(dev) {
		attemptCtx, cancel := context.WithTimeout(ctx, budget)

		isMTLS, resp, proved, err := p.address(attemptCtx, address, strings.TrimSpace(dev.Hostname))
		cancel()
		if err == nil {
			return address, isMTLS, resp, proved, nil
		}
		// Another address cannot fix a missing selected-name binding or a
		// proved identity mismatch. Preserve that refusal before recovery.
		if errors.Is(err, certs.ErrExpectedDeviceIdentity) || IdentityFailure(err) {
			return "", false, nil, certs.WendyIdentity{}, err
		}
		probeErrors = append(probeErrors, err)
		if ctx.Err() != nil {
			break
		}
	}
	if len(probeErrors) == 0 {
		probeErrors = append(probeErrors, fmt.Errorf("no LAN address available for %q", dev.DisplayName))
	}
	return "", false, nil, certs.WendyIdentity{}, errors.Join(probeErrors...)
}

// Version queries a single LAN device's gRPC endpoint to populate
// version metadata. It also returns whether that connection used mTLS.
func (p Probe) Version(ctx context.Context, dev models.LANDevice) (models.LANDevice, bool, error) {
	_, isMTLS, resp, proved, err := p.AgentVersion(ctx, dev)
	if err != nil {
		return dev, false, err
	}
	dev = StampProvedIdentity(dev, proved)
	// The probe may have been answered in plaintext by any host on the network,
	// and these three strings are rendered as they are.
	dev.AgentVersion = discovery.SanitiseDisplayName(resp.GetVersion())
	dev.DeviceType = resp.GetDeviceType()
	dev.OS = discovery.SanitiseDisplayName(resp.GetOs())
	dev.OSVersion = discovery.SanitiseDisplayName(resp.GetOsVersion())
	dev.CPUArchitecture = resp.GetCpuArchitecture()
	return dev, isMTLS, nil
}

// StampProvedIdentity sets a LAN row's identity to what TLS proved (none when it
// proved nothing); a mesh row's identity belongs to the router observation.
func StampProvedIdentity(dev models.LANDevice, proved certs.WendyIdentity) models.LANDevice {
	if !dev.Mesh {
		dev.PrincipalURI, dev.TenantUUID = proved.Principal, proved.TenantUUID
	}
	return dev
}

// Resolve stamps the authoritative transport and any available failure detail.
func (p Probe) Resolve(ctx context.Context, dev models.LANDevice) (models.LANDevice, error) {
	resolved, isMTLS, err := p.Version(ctx, dev)
	if err != nil {
		if p.Failure != nil {
			dev.ProbeFailure = p.Failure(dev, err)
		}
		return dev, err
	}
	resolved.ProbeFailure = nil
	resolved.IsMTLS = isMTLS
	return resolved, nil
}

// Discovery may use mesh:NAME instead of a canonical selector. Only the
// signed directory can promote such a name to a concrete mesh endpoint.
func meshAgent(ctx context.Context, selector string) (*grpcclient.AgentConnection, error) {
	if !strings.HasPrefix(selector, "mesh://") {
		name := strings.TrimPrefix(selector, "mesh:")
		target, matched, err := meshconnect.ResolveName(ctx, name, sessionbroker.ReadOperatorDirectoryAutomatic)
		if err != nil {
			return nil, err
		}
		if !matched {
			return nil, fmt.Errorf("mesh device %q is not reachable", name)
		}
		selector = target
	}
	route, err := meshconnect.Target(ctx, selector)
	if err != nil {
		return nil, err
	}
	if route.Agent == nil {
		return nil, errors.New("mesh target has no WendyOS agent")
	}
	return route.Agent, nil
}
