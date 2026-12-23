package meshcatalog

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// CloudCatalogue aggregates runtime state across app namespaces. Only its
// reporting goroutine accesses the network. The bridge event loops never wait on it.
type CloudCatalogue struct {
	mu        sync.RWMutex
	changes   chan struct{}
	policies  map[string]appconfig.ServiceDiscoveryPolicy
	published map[string]map[string]*pb.ServicePublication
	view      map[Key]Record
}

func NewCloudCatalogue() *CloudCatalogue {
	return &CloudCatalogue{
		changes: make(chan struct{}, 1), policies: make(map[string]appconfig.ServiceDiscoveryPolicy),
		published: make(map[string]map[string]*pb.ServicePublication),
	}
}

func (c *CloudCatalogue) notify() {
	select {
	case c.changes <- struct{}{}:
	default:
	}
}

func (c *CloudCatalogue) SetApp(owner string, policy appconfig.ServiceDiscoveryPolicy) {
	c.mu.Lock()
	c.policies[owner] = policy
	c.mu.Unlock()
	c.notify()
}

func (c *CloudCatalogue) RemoveApp(owner string) {
	c.mu.Lock()
	delete(c.policies, owner)
	delete(c.published, owner)
	c.mu.Unlock()
	c.notify()
}

func (c *CloudCatalogue) Publish(owner string, spec PublishSpec) {
	c.mu.Lock()
	if c.published[owner] == nil {
		c.published[owner] = make(map[string]*pb.ServicePublication)
	}
	txt := make([][]byte, len(spec.TXT))
	for i, entry := range spec.TXT {
		txt[i] = []byte(entry)
	}
	c.published[owner][spec.ServiceID] = &pb.ServicePublication{
		AppId: spec.AppID, ServiceId: spec.ServiceID, ServiceType: spec.Type,
		Instance: spec.Instance, Port: uint32(spec.HostPort), Txt: txt,
	}
	c.mu.Unlock()
	c.notify()
}

func (c *CloudCatalogue) Withdraw(owner, serviceID string) {
	c.mu.Lock()
	delete(c.published[owner], serviceID)
	if len(c.published[owner]) == 0 {
		delete(c.published, owner)
	}
	c.mu.Unlock()
	c.notify()
}

func (c *CloudCatalogue) Snapshot(now time.Time) []Record {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var result []Record
	for _, record := range c.view {
		if record.LeaseRemaining(now) > 0 {
			result = append(result, record)
		}
	}
	return result
}

func (c *CloudCatalogue) clearView() {
	c.mu.Lock()
	c.view = nil
	c.mu.Unlock()
}

type cloudState struct {
	publications *pb.ServicePublications
	types        []string
}

func (c *CloudCatalogue) state() cloudState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	pubs := &pb.ServicePublications{}
	seen := make(map[[2]string]bool)
	for _, owner := range slices.Sorted(maps.Keys(c.published)) {
		entries := c.published[owner]
		for _, id := range slices.Sorted(maps.Keys(entries)) {
			service := entries[id]
			key := [2]string{service.AppId, service.ServiceId}
			if !seen[key] {
				pubs.Services = append(pubs.Services, service)
				seen[key] = true
			}
		}
	}
	types := make(map[string]bool)
	for _, policy := range c.policies {
		for _, rule := range policy.Browse {
			if rule.Scope()&appconfig.DiscoveryCloud != 0 {
				types[rule.Service] = true
			}
		}
	}
	if types["*"] {
		return cloudState{pubs, []string{"*"}}
	}
	return cloudState{pubs, slices.Sorted(maps.Keys(types))}
}

// Run borrows the enrolled agent's gRPC channel and owns a separate RPC.
func (c *CloudCatalogue) Run(ctx context.Context, conn grpc.ClientConnInterface, device meshid.Device, logger *zap.Logger) {
	const firstDenial = 30 * time.Second
	denialDelay := firstDenial
	for ctx.Err() == nil {
		last := c.state()
		if len(last.publications.Services) == 0 && len(last.types) == 0 {
			select {
			case <-ctx.Done():
			case <-c.changes:
			}
			continue
		}
		err := c.sync(ctx, pb.NewServiceDiscoveryServiceClient(conn), device, &last)
		if ctx.Err() != nil {
			return
		}
		// Each denial is audited. Give operators time to grant access without
		// delaying a corrected set of publications or subscriptions.
		if status.Code(err) == codes.PermissionDenied {
			logger.Warn("Cloud discovery grant required", zap.Duration("retry", denialDelay))
			if c.waitForChange(ctx, denialDelay, last) {
				denialDelay = firstDenial
			} else {
				denialDelay = min(2*denialDelay, 5*time.Minute)
			}
			continue
		}
		denialDelay = firstDenial
		delay := 2 * time.Second
		switch status.Code(err) {
		case codes.InvalidArgument, codes.ResourceExhausted:
			logger.Warn("Cloud discovery state was rejected", zap.Error(err))
			delay = 30 * time.Second
		case codes.Unimplemented:
			logger.Debug("Cloud API does not support service discovery", zap.Error(err))
			delay = 15 * time.Minute
		default:
			logger.Debug("Cloud discovery stream ended", zap.Error(err))
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

// Ignore queued notifications and local-only updates that leave the Cloud state unchanged.
func (c *CloudCatalogue) waitForChange(ctx context.Context, delay time.Duration, last cloudState) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-c.changes:
			next := c.state()
			if !proto.Equal(last.publications, next.publications) || !slices.Equal(last.types, next.types) {
				return true
			}
		}
	}
}

type discoveryReply struct {
	view *pb.SyncServicesResponse
	err  error
}

func (c *CloudCatalogue) sync(ctx context.Context, client pb.ServiceDiscoveryServiceClient, device meshid.Device, last *cloudState) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer c.clearView()
	stream, err := client.SyncServices(ctx)
	if err != nil {
		return err
	}
	replies := make(chan discoveryReply, 1)
	go func() {
		for {
			view, err := stream.Recv()
			select {
			case replies <- discoveryReply{view, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	heartbeat := time.NewTicker(30 * time.Second)
	defer heartbeat.Stop()
	var revision, sequence uint64
	refresh := true
	for {
		next := c.state()
		update := &pb.SyncServicesRequest{}
		if revision == 0 || !proto.Equal(last.publications, next.publications) || (refresh && len(next.publications.Services) != 0) {
			update.Publications = next.publications
		}
		if revision == 0 || !slices.Equal(last.types, next.types) {
			revision++
			sequence = 0
			update.Subscriptions = &pb.ServiceSubscriptions{ServiceTypes: next.types, Revision: revision}
		}
		if update.Publications != nil || update.Subscriptions != nil {
			// A denial can follow any update, including one on a long-lived stream.
			*last = next
			if err := stream.Send(update); err != nil {
				if !errors.Is(err, io.EOF) {
					return err
				}
				// gRPC delivers the actual server status to Recv, even when
				// Send sees the close first.
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case reply := <-replies:
						if reply.err != nil {
							return reply.err
						}
					}
				}
			}
		}
		refresh = false
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.changes:
		case <-heartbeat.C:
			refresh = true
		case reply := <-replies:
			if reply.err != nil {
				return reply.err
			}
			if reply.view.SubscriptionRevision == revision {
				if err := c.applyView(reply.view, device.Tenant(), time.Now(), sequence); err != nil {
					return err
				}
				sequence = reply.view.ViewSequence
			}
		}
	}
}

// applyView replaces a snapshot or applies a sequential delta atomically for
// bridge readers. The caller discards responses for older subscription revisions.
func (c *CloudCatalogue) applyView(view *pb.SyncServicesResponse, tenant meshid.Tenant, now time.Time, sequence uint64) error {
	delta := view.Delta
	if view.ViewSequence == 0 || view.ViewSequence != sequence+1 || (delta != nil && sequence == 0) {
		return errors.New("Cloud discovery view is missing its predecessor")
	}

	entries := view.Services
	if delta != nil {
		if len(entries) != 0 {
			return errors.New("Cloud discovery response combined a snapshot and a delta")
		}
		entries = delta.Upserts
	}
	upserts := make(map[Key]Record, len(entries))
	for _, entry := range entries {
		record, ok := cloudRecord(entry, tenant, now)
		if ok {
			upserts[record.Key] = record
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if delta == nil {
		c.view = upserts
		return nil
	}

	leases := make(map[string]time.Time, len(delta.Leases))
	for _, lease := range delta.Leases {
		device, err := meshid.ParseDevice(tenant, lease.GetDeviceId())
		deadline := cloudLeaseDeadline(lease.GetExpiresAtUnixMillis(), now)
		if err == nil && !deadline.IsZero() {
			leases[device.Principal()] = deadline
		}
	}
	if len(leases) != 0 {
		for key, record := range c.view {
			if deadline, found := leases[key.Device]; found {
				c.view[key] = cloudRecordWithLease(record, now, deadline)
			}
		}
	}
	for _, removal := range delta.Removals {
		device, err := meshid.ParseDevice(tenant, removal.GetDeviceId())
		if err == nil {
			delete(c.view, Key{Mesh: "default", Device: device.Principal(), AppID: removal.GetAppId(), ServiceID: removal.GetServiceId()})
		}
	}
	maps.Copy(c.view, upserts)
	return nil
}

func cloudRecord(entry *pb.DiscoveredAppService, tenant meshid.Tenant, now time.Time) (Record, bool) {
	device, err := meshid.ParseDevice(tenant, entry.GetDeviceId())
	service := entry.GetService()
	deadline := cloudLeaseDeadline(entry.GetExpiresAtUnixMillis(), now)
	if err != nil || service == nil || service.Port == 0 || service.Port > 65535 || deadline.IsZero() {
		return Record{}, false
	}
	txt := make([]string, len(service.Txt))
	for i, entry := range service.Txt {
		txt[i] = string(entry)
	}
	record := Record{
		Version: 1, Generation: 1, Key: Key{Mesh: "default", Device: device.Principal(),
			AppID: service.AppId, ServiceID: service.ServiceId},
		Type: service.ServiceType, Instance: service.Instance, HostPort: uint16(service.Port),
		TXT: txt,
	}
	record = cloudRecordWithLease(record, now, deadline)
	// An expired record is hidden from browse and dialing, but its metadata
	// must survive so a later lease refresh can make it visible again.
	return record, record.Validate(time.UnixMilli(record.Issued)) == nil
}

func cloudLeaseDeadline(millis int64, now time.Time) time.Time {
	deadline := time.UnixMilli(millis)
	if millis <= 0 || deadline.After(now.Add(MaxLease)) {
		return time.Time{}
	}
	return deadline
}

func cloudRecordWithLease(record Record, now, deadline time.Time) Record {
	record.Issued = min(now.UnixMilli(), deadline.UnixMilli()-1)
	record.Expires = deadline.UnixMilli()
	return record
}
