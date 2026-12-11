package meshcatalog

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCloudDiscoveryViewAppliesDeltaAndRefreshesExpiredRecords(t *testing.T) {
	tenant, err := meshid.ParseTenant("40970000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	const publisher = "40970000-0000-4000-8000-000000000011"
	const other = "40970000-0000-4000-8000-000000000012"
	const app = "com.example.discovery"
	c := NewCloudCatalogue()
	now := time.UnixMilli(1_800_000_000_000)
	stale := now.Add(-time.Second)
	longer := now.Add(time.Minute)
	otherExpiry := now.Add(40 * time.Second)
	service := func(device, name string, port uint32, expires time.Time) *pb.DiscoveredAppService {
		return &pb.DiscoveredAppService{
			DeviceId: device, ExpiresAtUnixMillis: expires.UnixMilli(),
			Service: &pb.ServicePublication{AppId: app, ServiceId: name, ServiceType: "_http._tcp", Instance: name, Port: port},
		}
	}
	snapshot := &pb.SyncServicesResponse{ViewSequence: 1, Services: []*pb.DiscoveredAppService{
		service(publisher, "unchanged", 8080, stale),
		service(publisher, "changed", 8080, longer),
		service(publisher, "removed", 8080, longer),
		service(other, "other", 8080, otherExpiry),
	}}
	if err := c.applyView(snapshot, tenant, now, 0); err != nil {
		t.Fatal(err)
	}
	if len(c.Snapshot(now)) != 3 {
		t.Fatal("expired record was exposed")
	}
	updated := &pb.SyncServicesResponse{ViewSequence: 2, Delta: &pb.ServiceDiscoveryDelta{
		Upserts: []*pb.DiscoveredAppService{
			service(publisher, "changed", 8081, now.Add(45*time.Second)),
			service(publisher, "inserted", 8082, longer),
		},
		Removals: []*pb.ServiceDiscoveryKey{{DeviceId: publisher, AppId: app, ServiceId: "removed"}},
		Leases:   []*pb.ServicePublisherLease{{DeviceId: publisher, ExpiresAtUnixMillis: longer.UnixMilli()}},
	}}
	if err := c.applyView(updated, tenant, now, 1); err != nil {
		t.Fatal(err)
	}
	records := make(map[string]Record)
	for _, record := range c.Snapshot(now) {
		records[record.Key.ServiceID] = record
	}
	if len(records) != 4 || records["removed"].Key.ServiceID != "" {
		t.Fatalf("incorrect service membership after delta: %v", records)
	}
	if records["unchanged"].Expires != longer.UnixMilli() ||
		records["changed"].Expires != now.Add(45*time.Second).UnixMilli() ||
		records["changed"].HostPort != 8081 || records["inserted"].HostPort != 8082 ||
		records["other"].Expires != otherExpiry.UnixMilli() {
		t.Fatalf("incorrect descriptor or lease after delta: %v", records)
	}

	if err := c.applyView(&pb.SyncServicesResponse{}, tenant, now, 0); err == nil {
		t.Fatal("accepted a snapshot without a sequence")
	}
	gap := &pb.SyncServicesResponse{ViewSequence: 4, Delta: &pb.ServiceDiscoveryDelta{
		Removals: []*pb.ServiceDiscoveryKey{{DeviceId: other, AppId: app, ServiceId: "other"}},
	}}
	if err := c.applyView(gap, tenant, now, 2); err == nil || len(c.Snapshot(now)) != 4 {
		t.Fatal("a delta without its predecessor modified the view")
	}
	if err := c.applyView(&pb.SyncServicesResponse{ViewSequence: 1, Delta: &pb.ServiceDiscoveryDelta{}}, tenant, now, 0); err == nil {
		t.Fatal("accepted a delta without a snapshot")
	}
	if err := c.applyView(&pb.SyncServicesResponse{SubscriptionRevision: 2, ViewSequence: 1}, tenant, now, 0); err != nil || len(c.Snapshot(now)) != 0 {
		t.Fatalf("empty snapshot did not replace the previous subscription view: %v", err)
	}
}

func TestCloudDiscoveryKeepsServerStatusAfterSendEOF(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := NewCloudCatalogue().sync(ctx, closedDiscoveryClient{}, meshid.Device{})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("expected Unimplemented for backoff, got %v", err)
	}
}

type closedDiscoveryClient struct {
	pb.ServiceDiscoveryServiceClient
}

func (closedDiscoveryClient) SyncServices(context.Context, ...grpc.CallOption) (pb.ServiceDiscoveryService_SyncServicesClient, error) {
	return closedDiscoveryStream{}, nil
}

type closedDiscoveryStream struct {
	pb.ServiceDiscoveryService_SyncServicesClient
}

func (closedDiscoveryStream) Send(*pb.SyncServicesRequest) error { return io.EOF }
func (closedDiscoveryStream) Recv() (*pb.SyncServicesResponse, error) {
	return nil, status.Error(codes.Unimplemented, "RPC unavailable")
}
