package topology

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	mt "github.com/wendylabsinc/wendy/go/internal/shared/meshtopology"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// One owner per live run reconciles membership and report replacements.
// Worker goroutines never touch the owner's map or publish directly to clients.
type reporter struct {
	endpoint   reporterEndpoint
	device     meshid.Device
	cancel     context.CancelFunc
	received   bool
	report     mt.Report
	staleSince time.Time
}

// A legacy endpoint remains unsupported until its signed capabilities or
// service identity change. Periodic lease and route renewals do not count.
type reporterEndpoint struct {
	platform, transport, version string
	port                         uint16
	offersTopology               bool
}

type update struct {
	source *reporter
	report mt.Report
}

func (e *Engine) collectLive(f *feed, b binding) error {
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	streams := make(map[meshid.Device]*reporter)
	updates := make(chan update, maxParallel)
	starts := make(chan struct{}, maxParallel)
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	baselineDue := time.Now().Add(collectionTimeout)
	var ready bool
	for {
		if !e.active(b) || ctx.Err() != nil {
			return unavailable
		}
		s := e.cfg.Snapshot()
		if s.Self != e.cfg.Self {
			return unavailable
		}
		ids, partial, live := reporters(s)
		g := mt.Direct(s)
		g.Partial = partial
		pending := 0
		for _, id := range ids {
			m := live[id]
			_, offers := m.Roles[Role]
			endpoint := reporterEndpoint{platform: m.Platform, transport: m.AgentTransport, port: m.AgentPort, offersTopology: offers}
			if m.Agent != nil {
				endpoint.version = m.Agent.Version
			}
			source := streams[id]
			if source != nil && source.report.Status == mt.Unsupported && source.endpoint != endpoint {
				source.cancel()
				source = nil
			}
			if source == nil {
				call, stop := context.WithCancel(ctx)
				source = &reporter{device: id, endpoint: endpoint, cancel: stop, report: mt.Report{Status: mt.Unavailable}}
				streams[id] = source
				go e.watchPeer(call, b.run, source, updates, starts)
			}
			if !source.received {
				pending++
			}
			if !source.staleSince.IsZero() {
				age := time.Since(source.staleSince)
				source.report.StaleAge = uint32(age / time.Second)
				if age >= collectionTimeout {
					source.report = mt.Report{Status: mt.Unavailable}
					source.staleSince = time.Time{}
				}
			}
			g.Reports[id] = source.report
		}
		for id, r := range streams {
			if _, ok := g.Reports[id]; !ok {
				r.cancel()
				delete(streams, id)
			}
		}
		if ready || pending == 0 || !time.Now().Before(baselineDue) {
			ready = true
			decorate(&g, s)
			f.publish(g)
		}
		// Apply only the final net changes in the next interval. Flush the first
		// snapshot immediately once all initial observations have arrived.
	wait:
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
				break wait
			case u := <-updates:
				r := u.source
				if streams[r.device] != r {
					continue
				}
				if !r.received {
					r.received = true
					pending--
				}
				if u.report.Status == mt.Unavailable && (r.report.Status == mt.Current || r.report.Status == mt.Stale) {
					if r.staleSince.IsZero() {
						r.staleSince = time.Now()
					}
					r.report.Status = mt.Stale
				} else {
					r.report = u.report
					r.staleSince = time.Time{}
				}
				if !ready && pending == 0 {
					break wait
				}
			}
		}
	}
}

func (e *Engine) watchPeer(ctx context.Context, run uint64, source *reporter, updates chan<- update, starts chan struct{}) {
	emit := func(r mt.Report) error {
		select {
		case updates <- update{source, r}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	delay := time.Second
	for {
		select {
		case starts <- struct{}{}:
		case <-ctx.Done():
			return
		}
		// Limit simultaneous handshakes and time to the first complete report.
		// A quiet healthy watch keeps neither a timer nor a dial permit.
		call, cancel := context.WithCancel(ctx)
		initial := time.AfterFunc(peerTimeout, cancel)
		waiting := true
		var first time.Time
		release := func() {
			if waiting {
				waiting = false
				initial.Stop()
				<-starts
			}
		}
		decoder := mt.NewDecoder(e.cfg.Self.Tenant(), source.device, false)
		err := e.cfg.Peer.WatchDirectLinks(call, source.device, &pb.ReporterRequest{CollectorRun: run}, func(frame *pb.TopologyFrame) error {
			g, ok, err := decoder.Apply(frame)
			if err != nil {
				return wireError(err)
			}
			if !ok {
				return nil
			}
			if err := call.Err(); err != nil {
				return err
			}
			if waiting {
				first = time.Now()
			}
			release()
			return emit(checkedReport(g, source.device, nil))
		})
		release()
		cancel()
		if ctx.Err() != nil {
			return
		}
		if status.Code(err) == codes.Unimplemented {
			_ = emit(mt.Report{Status: mt.Unsupported})
			return
		}
		if !first.IsZero() && time.Since(first) >= peerTimeout {
			delay = time.Second
		}
		if emit(mt.Report{Status: mt.Unavailable}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(30*time.Second, 2*delay)
	}
}
