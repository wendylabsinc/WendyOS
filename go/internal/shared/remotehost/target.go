package remotehost

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

// TargetBase resolves and verifies the device, registry and agent port once
// for all images going to the same target. Each image supplies its repository.
func TargetBase(ctx context.Context, target *grpcclient.AgentConnection) (*agentpbv2.PushTarget, error) {
	if target == nil || target.Conn == nil {
		return nil, errors.New("remote build requires a connected target")
	}
	var remote peer.Peer
	resp, err := agentpbv2.NewWendyProvisioningServiceClient(target.Conn).IsProvisioned(ctx, &agentpbv2.IsProvisionedRequest{}, grpc.Peer(&remote))
	if err != nil {
		return nil, fmt.Errorf("determining the target device's wendy net identity: %w", err)
	}
	prov, ok := resp.GetResponseType().(*agentpbv2.IsProvisionedResponse_Provisioned)
	if !ok {
		return nil, fmt.Errorf("the target device is not enrolled, so a build host cannot reach its registry; run 'wendy device enroll' for the target or omit --build-host")
	}
	if _, err := meshid.ParseDeviceUUID(prov.Provisioned.GetAssetUuid()); err != nil {
		return nil, fmt.Errorf("the target agent does not report a certificate device UUID; update and enroll it before remote delivery: %w", err)
	}
	device, err := VerifiedDevice(target, &remote, prov.Provisioned)
	if err != nil {
		return nil, err
	}
	agentOS, err := targetAgentOS(ctx, target)
	if err != nil {
		return nil, err
	}
	agentPort, err := AgentPort(ctx, target)
	if err != nil {
		return nil, fmt.Errorf("determining the target device's agent port: %w", err)
	}
	return &agentpbv2.PushTarget{
		AssetUuid:    device.UUID().String(),
		RegistryPort: uint32(RegistryPort(agentOS)),
		AgentPort:    agentPort,
	}, nil
}

// VerifiedDevice binds the destination to the peer the CLI
// actually reached before sending its UUID to a build host. The RPC response
// cannot redirect delivery to another device, even in the same tenant.
func VerifiedDevice(conn *grpcclient.AgentConnection, remote *peer.Peer, reported *agentpbv2.ProvisionedResponse) (meshid.Device, error) {
	identity, verified := conn.ObservedServerIdentity()
	if !verified && remote != nil {
		if info, ok := remote.AuthInfo.(credentials.TLSInfo); ok && info.State.HandshakeComplete && len(info.State.PeerCertificates) != 0 {
			var err error
			identity, verified, err = certs.IdentityFromCert(info.State.PeerCertificates[0])
			if err != nil {
				return meshid.Device{}, fmt.Errorf("invalid authenticated delivery target: %w", err)
			}
		}
	}
	device, err := meshid.DeviceFromPrincipal(identity.Principal)
	if !verified || err != nil {
		return meshid.Device{}, errors.New("authenticated device UUID unavailable for remote delivery")
	}
	if reported.GetPrincipalUri() != device.Principal() || reported.GetAssetUuid() != device.UUID().String() {
		return meshid.Device{}, errors.New("delivery target enrollment disagrees with its authenticated device")
	}
	if conn.CertInfo != nil {
		if tenant := conn.CertInfo.TenantUUID(); tenant != "" && tenant != device.Tenant().String() {
			return meshid.Device{}, errors.New("delivery target is outside the connection operator's tenant")
		}
	}
	return device, nil
}

// Repository is the image name a single-service app's remote build pushes
// to. It must match the reference the deploy path then creates the container
// from, so it is derived rather than formatted twice.
func Repository(appID string) string {
	return strings.ToLower(appID) + ":latest"
}

// AgentPort reports the mTLS endpoint the CLI actually used.
// Direct connections and their session proxies retain that address in Addr.
// Mesh connections retain a selector instead; resolve the advertised endpoint
// through the same session broker. Cloud connections have no network Addr and
// currently reach the standard provisioned-agent port, so use that default.
func AgentPort(ctx context.Context, target *grpcclient.AgentConnection) (uint32, error) {
	if target.Addr == "" {
		return uint32(agentdial.DefaultPort + agentdial.MTLSPortOffset), nil
	}
	address := target.Addr
	if _, matched, err := sessionbroker.ParseMeshSelector(address); err != nil {
		return 0, err
	} else if matched {
		address, err = sessionbroker.ConnectedOperatorAgentAddress(ctx, target)
		if err != nil {
			return 0, fmt.Errorf("resolving connected mesh endpoint: %w", err)
		}
	}
	_, portText, err := net.SplitHostPort(address)
	if err != nil {
		return 0, fmt.Errorf("parsing connected address %q: %w", address, err)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return 0, fmt.Errorf("invalid port in connected address %q", address)
	}
	return uint32(port), nil
}

func targetAgentOS(ctx context.Context, target *grpcclient.AgentConnection) (string, error) {
	resp, ok := target.CachedAgentVersion()
	if !ok {
		if target.AgentService == nil {
			return "", errors.New("target agent version service unavailable")
		}
		var err error
		resp, err = target.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
		if err != nil {
			return "", fmt.Errorf("querying the target device: %w", err)
		}
		target.CacheAgentVersion(resp)
	}
	if os := resp.GetOs(); os != "" {
		return os, nil
	}
	return "linux", nil
}

// RegistryPort returns the agent platform’s local image registry port.
func RegistryPort(agentOS string) int {
	if agentOS == "darwin" {
		return 5555
	}
	return 5000
}
