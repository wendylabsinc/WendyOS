package providers

import (
	"context"
	"crypto/x509"
	"errors"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/litetopology"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	lite "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// FullNetTopology binds the graph to the independently selected entry tenant.
// The entry does not have to be a reporter or the current collector.
func (p *MicroWendyProvider) FullNetTopology(parent context.Context, device models.ExternalDevice, watch bool, send func(meshid.Tenant, *pb.TopologyFrame) error) error {
	ctx, finish, cancel := litetopology.BeginSetup(parent, liteTopologySetupBudget)
	defer cancel()
	client, err := p.connectClient(ctx, device)
	if err != nil {
		return err
	}
	defer client.Close()
	if err := finish(); err != nil {
		return err
	}
	return readLiteFullTopology(ctx, client, device, watch, send)
}

type fullLiteTopologyClient interface {
	PeerCertificate() *x509.Certificate
	GetDeviceIdentity(time.Duration) (*liteclient.DeviceIdentity, error)
	EnrollmentStatus(time.Duration) (*lite.WendyComEnrollmentChallenge, error)
	MeshTopology(context.Context, *lite.WendyComTopologyRequest, func(*pb.TopologyFrame) error) error
	Close() error
}

func readLiteFullTopology(ctx context.Context, client fullLiteTopologyClient, device models.ExternalDevice, watch bool, send func(meshid.Tenant, *pb.TopologyFrame) error) error {
	var entry meshid.Device
	var err error
	if cert := client.PeerCertificate(); cert != nil {
		entry, err = meshid.DeviceFromCert(cert)
	} else if device.ConnectionInfo["type"] == "USB" {
		enrollment, err := topologyUSBEnrollment(ctx, client, device)
		if err != nil {
			return err
		}
		tenant, err := meshid.ParseTenant(enrollment.GetTenantId())
		if !enrollment.GetEnrolled() || err != nil {
			return status.Error(codes.Unauthenticated, "USB device has no enrolled tenant")
		}
		entry, err = meshid.ParseDevice(tenant, enrollment.GetDeviceId())
		if err != nil {
			return status.Error(codes.Unauthenticated, "invalid USB device enrollment")
		}
	}
	if err != nil || !entry.IsValid() {
		return status.Error(codes.Unauthenticated, "full topology requires an authenticated device or enrolled USB board")
	}
	id := device.ConnectionInfo["enrolledDeviceId"]
	if device.ConnectionInfo["type"] == "Cloud" {
		id = device.ConnectionInfo["deviceId"]
	}
	if id != "" && id != entry.UUID().String() {
		return status.Error(codes.PermissionDenied, "topology entry does not match the selected device")
	}
	if tenant := device.ConnectionInfo["tenantId"]; tenant != "" && tenant != entry.Tenant().String() {
		return status.Error(codes.PermissionDenied, "topology entry does not match the selected tenant")
	}
	req := &lite.WendyComTopologyRequest{Watch: watch, Scope: &lite.WendyComTopologyRequest_Full{Full: &pb.GetFullLocalMeshTopologyRequest{}}}
	seen := false
	receive := func(f *pb.TopologyFrame) error {
		seen = true
		return send(entry.Tenant(), f)
	}
	err = client.MeshTopology(ctx, req, receive)
	// BUSY can mean a snapshot does not fit one WendyCom response. Keep
	// the authenticated session and cancel the watch after one baseline.
	if !watch && !seen && status.Code(err) == codes.ResourceExhausted {
		req.Watch = true
		complete := errors.New("end of initial topology")
		err = client.MeshTopology(ctx, req, func(f *pb.TopologyFrame) error {
			if err := receive(f); err != nil {
				return err
			}
			if f.GetSnapshot() == pb.TopologyFrame_SNAPSHOT_COMPLETE || f.GetSnapshot() == pb.TopologyFrame_SNAPSHOT_END {
				return complete
			}
			return nil
		})
		if errors.Is(err, complete) {
			return nil
		}
	}
	return err
}

func topologyUSBEnrollment(ctx context.Context, client fullLiteTopologyClient, device models.ExternalDevice) (*lite.WendyComEnrollmentChallenge, error) {
	// Physical USB has no TLS leaf. Ask this board for its current
	// enrollment using the status-only command.
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	// A discovery row without an enrolled UUID can outlive the board
	// that occupied the port. Match its hardware ID in this session.
	if hardware := device.ConnectionInfo["deviceId"]; hardware != "" && device.ConnectionInfo["enrolledDeviceId"] == "" {
		identity, err := client.GetDeviceIdentity(3 * time.Second)
		if err != nil {
			return nil, err
		}
		if identity == nil || identity.ID != hardware {
			return nil, status.Error(codes.PermissionDenied, "topology entry does not match the selected USB board")
		}
	}
	return client.EnrollmentStatus(3 * time.Second)
}
