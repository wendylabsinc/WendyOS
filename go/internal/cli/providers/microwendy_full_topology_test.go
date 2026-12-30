package providers

import (
	"context"
	"crypto/x509"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	lite "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testFullClient struct {
	cert     *x509.Certificate
	usb      *lite.WendyComEnrollmentChallenge
	requests []bool
}

func (c *testFullClient) PeerCertificate() *x509.Certificate { return c.cert }
func (c *testFullClient) Close() error                       { return nil }
func (c *testFullClient) GetDeviceIdentity(time.Duration) (*liteclient.DeviceIdentity, error) {
	return &liteclient.DeviceIdentity{ID: "hardware"}, nil
}
func (c *testFullClient) EnrollmentStatus(time.Duration) (*lite.WendyComEnrollmentChallenge, error) {
	return c.usb, nil
}
func (c *testFullClient) MeshTopology(_ context.Context, req *lite.WendyComTopologyRequest, send func(*pb.TopologyFrame) error) error {
	c.requests = append(c.requests, req.Watch)
	if req.GetFull() == nil {
		return status.Error(codes.InvalidArgument, "missing full topology request")
	}
	if !req.Watch {
		return status.Error(codes.ResourceExhausted, "oversized")
	}
	if err := send(&pb.TopologyFrame{Snapshot: pb.TopologyFrame_SNAPSHOT_BEGIN}); err != nil {
		return err
	}
	if err := send(&pb.TopologyFrame{Snapshot: pb.TopologyFrame_SNAPSHOT_END}); err != nil {
		return err
	}
	return send(&pb.TopologyFrame{Snapshot: pb.TopologyFrame_SNAPSHOT_DELTA})
}

func TestFullMeshLiteEntryAndFallback(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	const id = "00000000-0000-4000-8000-000000000001"
	uri, err := url.Parse("spiffe://wendy.sh/tenant/" + tenant + "/device/" + id)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"Cloud", "USB", "USB hardware", "USB replaced", "missing auth", "wrong tenant", "wrong device", "watch"} {
		t.Run(kind, func(t *testing.T) {
			info := map[string]string{"type": "Cloud", "deviceId": id, "tenantId": tenant}
			client := &testFullClient{cert: &x509.Certificate{URIs: []*url.URL{uri}}}
			want := codes.OK
			switch kind {
			case "USB", "USB hardware", "USB replaced":
				info = map[string]string{"type": "USB", "deviceId": "hardware", "enrolledDeviceId": id}
				if kind != "USB" {
					delete(info, "enrolledDeviceId")
				}
				if kind == "USB replaced" {
					info["deviceId"] = "previous"
					want = codes.PermissionDenied
				}
				client.cert = nil
				client.usb = &lite.WendyComEnrollmentChallenge{Enrolled: true, TenantId: tenant, DeviceId: id}
			case "missing auth":
				client.cert = nil
				want = codes.Unauthenticated
			case "wrong tenant":
				info["tenantId"] = id
				want = codes.PermissionDenied
			case "wrong device":
				info["deviceId"] = tenant
				want = codes.PermissionDenied
			}
			count := 0
			err := readLiteFullTopology(t.Context(), client, models.ExternalDevice{ConnectionInfo: info}, kind == "watch", func(scope meshid.Tenant, _ *pb.TopologyFrame) error {
				if scope.String() != tenant {
					t.Fatalf("entry tenant %s", scope)
				}
				count++
				return nil
			})
			if status.Code(err) != want {
				t.Fatalf("got %v, expected %v", err, want)
			}
			switch {
			case want != codes.OK:
				if count != 0 || len(client.requests) != 0 {
					t.Fatal("queried unauthenticated session")
				}
			case kind == "watch":
				if count != 3 || !slices.Equal(client.requests, []bool{true}) {
					t.Fatal(count, client.requests)
				}
			default:
				if count != 2 || !slices.Equal(client.requests, []bool{false, true}) {
					t.Fatal(count, client.requests)
				}
			}
		})
	}
}
