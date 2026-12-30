package topology

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	mt "github.com/wendylabsinc/wendy/go/internal/shared/meshtopology"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	recoveryTimeout = 30 * time.Second
	// A settled watch may need to wait for run withdrawal, election, signed
	// manifest propagation and a cold collection over several radio hops.
	handoffTimeout = 90 * time.Second
)

// A feed owns exactly one local collection or one upstream subscription.
// Consumers retain an independent encoder and observe the latest immutable
// graph. Slow consumers never block collection or accumulate event queues.
type feed struct {
	ctx        context.Context
	cancel     context.CancelFunc
	users      int // under Engine.mu
	mu         sync.Mutex
	graph      mt.Graph
	staleSince map[meshid.Device]time.Time
	changed    chan struct{}
	err        error
}

// Ignore locally advancing stale ages for notifications. New readers still
// receive the current age in their initial baseline.
func sameGraph(a, b mt.Graph) bool {
	reportsEqual := func(x, y mt.Report) bool {
		return x.Status == y.Status && slices.Equal(x.Links, y.Links)
	}
	detailsEqual := func(x, y mt.Detail) bool {
		return x.Name == y.Name && x.Platform == y.Platform && x.AgentVersion == y.AgentVersion &&
			x.OS == y.OS && x.OSVersion == y.OSVersion && x.DeviceType == y.DeviceType &&
			x.CPUArchitecture == y.CPUArchitecture && x.Unavailable == y.Unavailable && slices.Equal(x.Caps, y.Caps)
	}
	return a.Tenant == b.Tenant && a.Partial == b.Partial && maps.EqualFunc(a.Reports, b.Reports, reportsEqual) && maps.EqualFunc(a.Details, b.Details, detailsEqual)
}

func (f *feed) publish(g mt.Graph) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return
	}
	// A forwarded feed receives an initial age but no per-second updates.
	// Record when each stale interval began for late subscribers and Get.
	for id := range f.staleSince {
		if g.Reports[id].Status != mt.Stale {
			delete(f.staleSince, id)
		}
	}
	for id, r := range g.Reports {
		if r.Status == mt.Stale {
			if f.staleSince == nil {
				f.staleSince = make(map[meshid.Device]time.Time)
			}
			if _, ok := f.staleSince[id]; !ok {
				f.staleSince[id] = time.Now().Add(-time.Duration(r.StaleAge) * time.Second)
			}
		}
	}
	same := sameGraph(f.graph, g)
	f.graph = g
	if same {
		return
	}
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *feed) next(ctx context.Context) (mt.Graph, <-chan struct{}, error) {
	for {
		f.mu.Lock()
		g, changed, err := f.graph, f.changed, f.err
		if len(f.staleSince) > 0 {
			g.Reports = maps.Clone(g.Reports)
			for id, since := range f.staleSince {
				r := g.Reports[id]
				r.StaleAge = max(r.StaleAge, uint32(time.Since(since)/time.Second))
				g.Reports[id] = r
			}
		}
		f.mu.Unlock()
		if err != nil {
			return mt.Graph{}, nil, err
		}
		if f.ctx.Err() != nil {
			return mt.Graph{}, nil, unavailable
		}
		if g.Reports != nil {
			return g, changed, nil
		}
		select {
		case <-ctx.Done():
			return mt.Graph{}, nil, ctx.Err()
		case <-f.ctx.Done():
			return mt.Graph{}, nil, unavailable
		case <-changed:
		}
	}
}

func (e *Engine) subscribe(b binding) *feed {
	e.mu.Lock()
	defer e.mu.Unlock()
	if f := e.feeds[b]; f != nil {
		f.users++
		return f
	}
	ctx, cancel := context.WithCancel(e.ctx)
	f := &feed{ctx: ctx, cancel: cancel, users: 1, changed: make(chan struct{})}
	e.feeds[b] = f
	go func() {
		var err error
		if b.holder == e.cfg.Self {
			err = e.collectLive(f, b)
		} else {
			err = e.follow(f, b)
		}
		if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
			err = unavailable
		}
		f.mu.Lock()
		f.err = err
		close(f.changed)
		f.mu.Unlock()
		cancel()
		e.mu.Lock()
		if e.feeds[b] == f {
			delete(e.feeds, b)
		}
		e.mu.Unlock()
	}()
	return f
}

func (e *Engine) release(b binding, f *feed) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f.users--
	if f.users == 0 {
		if e.feeds[b] == f {
			delete(e.feeds, b)
		}
		f.cancel()
	}
}

func deliver(frame *pb.TopologyFrame, send func(*pb.TopologyFrame) error) error {
	if frame == nil {
		return nil
	}
	if frame.Snapshot == pb.TopologyFrame_SNAPSHOT_DELTA {
		return send(frame)
	}
	// Reserve space for the WendyCom envelope on small forwarding entries.
	parts, err := mt.Chunk(frame, 3500)
	if err != nil {
		return wireError(err)
	}
	for _, part := range parts {
		if err := send(part); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) WatchDirectLinks(ctx context.Context, caller meshid.Device, req *pb.ReporterRequest, send func(*pb.TopologyFrame) error) error {
	encoder := mt.NewEncoder(e.cfg.Self.Tenant(), e.cfg.Self, false)
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		g, err := e.direct(caller, req.GetCollectorRun())
		if err != nil {
			return err
		}
		frame, err := encoder.Encode(g)
		if err != nil {
			return wireError(err)
		}
		if err := deliver(frame, send); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.ctx.Done():
			return unavailable
		case <-tick.C:
		}
	}
}

// WatchGraph is the private terminal stream. A run change interrupts it.
// Only the entry device follows the new leader.
func (e *Engine) WatchGraph(ctx context.Context, req *pb.CollectorRequest, send func(*pb.TopologyFrame) error) error {
	_, err := e.stream(ctx, binding{e.cfg.Self, req.GetExpectedRun()}, req.GetIncludeDirectory(), time.Time{}, send)
	return err
}

// Watch retains an external subscription across bounded upstream recovery.
// Reset the downstream dictionary and issue a fresh baseline on each rebind.
func (e *Engine) Watch(ctx context.Context, send func(*pb.TopologyFrame) error) error {
	deadline := time.Now().Add(recoveryTimeout)
	delay := pollInterval
	var previous binding
	for {
		if time.Now().After(deadline) {
			return unavailable
		}
		b, err := e.resolve(ctx, time.Until(deadline))
		if err != nil {
			return err
		}
		if previous != b {
			delay = pollInterval
			previous = b
		}
		var started time.Time
		retry, err := e.stream(ctx, b, true, deadline, func(f *pb.TopologyFrame) error {
			if err := send(f); err != nil {
				return err
			}
			if f.Snapshot == pb.TopologyFrame_SNAPSHOT_COMPLETE || f.Snapshot == pb.TopologyFrame_SNAPSHOT_END {
				started = time.Now()
			}
			return nil
		})
		if !retry || e.ctx.Err() != nil || ctx.Err() != nil {
			return err
		}
		// A baseline followed immediately by EOF is still a flapping
		// connection. Avoid replaying entire graphs at the polling rate.
		if !started.IsZero() && time.Since(started) >= peerTimeout {
			// Renew the recovery budget only after a stable subscription.
			// An initial snapshot alone is not evidence of recovery.
			delay = pollInterval
			deadline = time.Now().Add(handoffTimeout)
		}
		e.suspect(b)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.ctx.Done():
			return unavailable
		case <-time.After(min(delay, time.Until(deadline))):
		}
		delay = min(2*time.Second, 2*delay)
	}
}

// The bool distinguishes upstream interruption from a failed downstream send.
// In particular an Unavailable returned by send must never trigger a retry.
func (e *Engine) stream(ctx context.Context, b binding, public bool, deadline time.Time, send func(*pb.TopologyFrame) error) (bool, error) {
	if !e.active(b) {
		return true, unavailable
	}
	f := e.subscribe(b)
	defer e.release(b, f)
	encoder := mt.NewEncoder(e.cfg.Self.Tenant(), meshid.Device{}, public)
	for {
		next := ctx
		var cancel context.CancelFunc
		if !deadline.IsZero() {
			next, cancel = context.WithDeadline(ctx, deadline)
		}
		g, changed, err := f.next(next)
		if cancel != nil {
			cancel()
			deadline = time.Time{}
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return false, unavailable
			}
		}
		// A terminal response (including a private admission failure) from
		// an obsolete binding says nothing about a replacement collector.
		// A denial from the current worker remains terminal.
		if !e.active(b) {
			return true, unavailable
		}
		if err != nil {
			switch status.Code(err) {
			case codes.Unavailable, codes.Canceled, codes.DeadlineExceeded:
				return true, err
			}
			return false, err
		}
		frame, err := encoder.Encode(g)
		if err != nil {
			return false, wireError(err)
		}
		if err := deliver(frame, send); err != nil {
			return false, err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return false, ctx.Err()
		case <-f.ctx.Done():
		}
	}
}

var needDirectory = errors.New("entry needs collector metadata")

func (e *Engine) follow(f *feed, b binding) error {
	err := e.followMode(f, b, false)
	if errors.Is(err, needDirectory) {
		return e.followMode(f, b, true)
	}
	return err
}

// A single transport reader feeds the local owner. Only that owner can commit
// graph changes, so a late callback from a discontinued stream cannot publish.
func (e *Engine) followMode(f *feed, b binding, include bool) error {
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	updates := make(chan mt.Graph)
	done := make(chan error, 1)
	go func() {
		decoder := mt.NewDecoder(e.cfg.Self.Tenant(), meshid.Device{}, include)
		req := &pb.CollectorRequest{ExpectedRun: b.run, IncludeDirectory: include}
		done <- e.cfg.Peer.WatchGraph(ctx, b.holder, req, func(frame *pb.TopologyFrame) error {
			g, ok, err := decoder.Apply(frame)
			if err != nil {
				return wireError(err)
			}
			if !ok {
				return nil
			}
			select {
			case updates <- g:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	initial := time.NewTimer(collectionTimeout + peerTimeout)
	defer initial.Stop()
	var latest mt.Graph
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			return collectorError(err)
		case <-initial.C:
			return unavailable
		case latest = <-updates:
			initial.Stop()
		case <-tick.C:
			if !e.active(b) {
				return unavailable
			}
			if include || latest.Reports == nil {
				continue
			}
		}
		if !e.active(b) {
			return unavailable
		}
		g := latest
		if !include {
			s := e.cfg.Snapshot()
			if s.Self != e.cfg.Self {
				return unavailable
			}
			if !decorate(&g, s) {
				return needDirectory
			}
		}
		f.publish(g)
	}
}
