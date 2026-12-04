package commands

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"github.com/wendylabsinc/wendy/go/internal/cli/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollmentproxy"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type offlineEnrollmentKey struct{}

func offlineEnrollmentRequested(ctx context.Context) bool {
	_, requested := ctx.Value(offlineEnrollmentKey{}).(uint16)
	return requested
}

// offlineEnrollmentStatus negotiates support before making a Cloud
// reservation and obtains the peer addresses from the actual RPC transport.
// The agent advertises the capability only on its USB gadget interface.
func offlineEnrollmentStatus(ctx context.Context, agent agentpbv2.WendyProvisioningServiceClient, args ...string) (peer.Peer, string, error) {
	var headers metadata.MD
	var observed peer.Peer
	ctx = metadata.AppendToOutgoingContext(ctx, enrollmentproxy.VersionHeader, enrollmentproxy.Version)
	ctx = metadata.AppendToOutgoingContext(ctx, args...)
	resp, err := agent.IsProvisioned(ctx, &agentpbv2.IsProvisionedRequest{}, grpc.Header(&headers), grpc.Peer(&observed))
	if err != nil {
		return observed, "", fmt.Errorf("checking USB enrollment: %w", err)
	}
	if resp.GetProvisioned() != nil {
		return observed, "", fmt.Errorf("device is already enrolled; no new enrollment was started")
	}
	if v := headers.Get(enrollmentproxy.VersionHeader); len(v) != 1 || v[0] != enrollmentproxy.Version {
		return observed, "", fmt.Errorf("this agent does not support --offline enrollment. Update the agent and connect over USB Ethernet")
	}
	staged := headers.Get(enrollmentproxy.StagedDeviceHeader)
	if len(staged) > 1 {
		return observed, "", fmt.Errorf("agent returned ambiguous staged enrollment state")
	}
	if len(staged) == 1 {
		return observed, staged[0], nil
	}
	return observed, "", nil
}

func prepareOfflineEnrollment(ctx context.Context, agent agentpbv2.WendyProvisioningServiceClient, observed peer.Peer, staged, directory string) (context.Context, error) {
	local, _ := observed.LocalAddr.(*net.TCPAddr)
	remote, _ := observed.Addr.(*net.TCPAddr)
	requestedPort, _ := ctx.Value(offlineEnrollmentKey{}).(uint16)
	bind, err := cloudenroll.StartUSBProxy(ctx, local, remote, directory, requestedPort)
	if err != nil {
		return nil, err
	}
	port := strconv.Itoa(bind.Port)
	_, current, err := offlineEnrollmentStatus(ctx, agent,
		enrollmentproxy.PortHeader, port, enrollmentproxy.DirectoryHeader, directory)
	if err != nil {
		if status.Code(err) != codes.Unavailable {
			return nil, err
		}
		device := &net.IPAddr{IP: remote.IP, Zone: remote.Zone}
		err = fmt.Errorf("USB proxy at %s for device %s: %w", bind, device, err)
		return nil, withNextSteps(err, "If the host firewall blocks the USB connection, allow that device to reach the proxy over TCP. Set --offline-proxy-port to use a fixed port.")
	}
	if current != staged {
		return nil, fmt.Errorf("staged enrollment changed while checking the USB proxy. Check the device's enrollment status")
	}
	return metadata.AppendToOutgoingContext(ctx, enrollmentproxy.VersionHeader, enrollmentproxy.Version, enrollmentproxy.PortHeader, port), nil
}
