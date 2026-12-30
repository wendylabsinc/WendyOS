// Package topology collects direct observations for the elected topology
// worker. Election alone does not open connections. Only reads create demand.
package topology

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshroles"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	mt "github.com/wendylabsinc/wendy/go/internal/shared/meshtopology"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const Role = "wendy.topology.v1"

const (
	maxReporters        = 256
	maxLinksPerReporter = 64
	maxParallel         = 8
	peerTimeout         = 6 * time.Second
	collectionTimeout   = 12 * time.Second
	resolveTimeout      = 5 * time.Second
	pollInterval        = 250 * time.Millisecond
)

// Peer pins each request to the authenticated same-tenant mesh endpoint.
// The caller owns the request lifetime and cancels it on a role transition.
type Peer interface {
	GetGraph(context.Context, meshid.Device, *pb.CollectorRequest) (*pb.TopologyFrame, error)
	GetDirectLinks(context.Context, meshid.Device, *pb.ReporterRequest) (*pb.TopologyFrame, error)
	WatchGraph(context.Context, meshid.Device, *pb.CollectorRequest, func(*pb.TopologyFrame) error) error
	WatchDirectLinks(context.Context, meshid.Device, *pb.ReporterRequest, func(*pb.TopologyFrame) error) error
}

type Roles interface {
	Lookup(string) meshroles.View
	Confirm(string, uint64) (bool, bool)
	Holds(string, meshid.Device, uint64) bool
}

type Config struct {
	Self     meshid.Device
	Snapshot func() localmesh.NodeSnapshot
	Roles    Roles
	Peer     Peer
}

type Engine struct {
	ctx   context.Context
	cfg   Config
	mu    sync.Mutex
	calls map[binding]*read
	feeds map[binding]*feed
}

type binding struct {
	holder meshid.Device
	run    uint64
}

func New(parent context.Context, cfg Config) *Engine {
	return &Engine{ctx: parent, cfg: cfg, calls: make(map[binding]*read), feeds: make(map[binding]*feed)}
}

var unavailable = status.Error(codes.Unavailable, "no ready topology collector for this mesh")

func (e *Engine) current() binding {
	v := e.cfg.Roles.Lookup(Role)
	if !v.Reachable || v.Run == 0 || !e.device(v.Holder) {
		return binding{}
	}
	return binding{v.Holder, v.Run}
}

func (e *Engine) device(id meshid.Device) bool {
	return id.IsValid() && id.Tenant() == e.cfg.Self.Tenant() && !id.IsOperator()
}

func (e *Engine) active(b binding) bool {
	if b.run == 0 || e.ctx.Err() != nil {
		return false
	}
	if b.holder == e.cfg.Self {
		ready, _ := e.cfg.Roles.Confirm(Role, b.run)
		return ready
	}
	return e.current() == b
}

// StopRun is safe to call from the role supervisor. The old worker may still
// be draining as the new run starts, so only revoke that exact acquisition.
func (e *Engine) StopRun(run uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := binding{e.cfg.Self, run}
	if f := e.feeds[key]; f != nil {
		f.cancel()
		delete(e.feeds, key)
	}
	if c := e.calls[key]; c != nil {
		c.cancel()
		delete(e.calls, key)
	}
}

// A stale signed advertisement can outlive its worker. Ask the manager for
// one live confirmation after a failed use, never after a viewer cancellation.
// The manager alone decides whether the exact run should be suppressed.
func (e *Engine) suspect(b binding) {
	if m, ok := e.cfg.Roles.(interface {
		Suspect(string, meshid.Device, uint64)
	}); ok && b.holder != e.cfg.Self {
		m.Suspect(Role, b.holder, b.run)
	}
}

func (e *Engine) resolve(ctx context.Context, timeout time.Duration) (binding, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for {
		if ctx.Err() != nil {
			return binding{}, ctx.Err()
		}
		if e.ctx.Err() != nil {
			return binding{}, unavailable
		}
		if b := e.current(); b.run != 0 {
			return b, nil
		}
		select {
		case <-e.ctx.Done():
			return binding{}, unavailable
		case <-ctx.Done():
			return binding{}, ctx.Err()
		case <-timer.C:
			return binding{}, unavailable
		case <-tick.C:
		}
	}
}

func (e *Engine) direct(caller meshid.Device, run uint64) (mt.Graph, error) {
	if !e.device(caller) || caller == e.cfg.Self || run == 0 || !e.cfg.Roles.Holds(Role, caller, run) {
		return mt.Graph{}, status.Error(codes.PermissionDenied, "current collector required")
	}
	s := e.cfg.Snapshot()
	if s.Self != e.cfg.Self || e.ctx.Err() != nil {
		return mt.Graph{}, unavailable
	}
	return mt.Direct(s), nil
}

// GetDirectLinks is terminal. The caller identity comes from the authenticated
// session and must still hold the named run when the snapshot is taken.
func (e *Engine) GetDirectLinks(ctx context.Context, caller meshid.Device, req *pb.ReporterRequest) (*pb.TopologyFrame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g, err := e.direct(caller, req.GetCollectorRun())
	if err != nil {
		return nil, err
	}
	return encode(g, e.cfg.Self, false)
}

func encode(g mt.Graph, direct meshid.Device, public bool) (*pb.TopologyFrame, error) {
	f, err := mt.NewEncoder(g.Tenant, direct, public).Encode(g)
	return f, wireError(err)
}

func wireError(err error) error {
	if errors.Is(err, mt.ErrLimit) {
		return status.Error(codes.ResourceExhausted, err.Error())
	}
	if err != nil {
		return status.Error(codes.DataLoss, err.Error())
	}
	return nil
}

// GetGraph never resolves a different leader. Even a pair of stale hints
// cannot turn this method into a chain of proxy calls.
func (e *Engine) GetGraph(ctx context.Context, req *pb.CollectorRequest) (*pb.TopologyFrame, error) {
	g, err := e.read(ctx, binding{e.cfg.Self, req.GetExpectedRun()})
	if err != nil {
		return nil, err
	}
	return encode(g, meshid.Device{}, req.GetIncludeDirectory())
}

// Get returns one stand-alone graph to an external caller at this entry.
func (e *Engine) Get(ctx context.Context) (*pb.TopologyFrame, error) {
	for attempt := 0; ; attempt++ {
		b, err := e.resolve(ctx, resolveTimeout)
		if err != nil {
			return nil, err
		}
		g, err := e.read(ctx, b)
		if err == nil {
			return encode(g, meshid.Device{}, true)
		}
		if attempt != 0 || status.Code(err) != codes.Unavailable || ctx.Err() != nil {
			return nil, err
		}
		e.suspect(b)
		// Give the recheck a chance to invalidate the stale binding before retry.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-e.ctx.Done():
			return nil, unavailable
		case <-time.After(pollInterval):
		}
	}
}

type read struct {
	cancel context.CancelFunc
	done   chan struct{}
	users  int
	cached bool
	graph  mt.Graph
	err    error
}

// Concurrent reads of a run share a single collection. No one reader owns
// the shared context. The last cancellation aborts all remaining work.
func (e *Engine) read(ctx context.Context, b binding) (mt.Graph, error) {
	if ctx.Err() != nil {
		return mt.Graph{}, ctx.Err()
	}
	if !e.active(b) {
		return mt.Graph{}, unavailable
	}
	e.mu.Lock()
	if f := e.feeds[b]; f != nil {
		f.users++
		e.mu.Unlock()
		defer e.release(b, f)
		g, _, err := f.next(ctx)
		if !e.active(b) {
			return mt.Graph{}, unavailable
		}
		return g, err
	}
	c := e.calls[b]
	if c == nil {
		budget := collectionTimeout
		if b.holder != e.cfg.Self {
			// Allow time to dial and return a partial result even when
			// the leader consumes its entire collection budget.
			budget += peerTimeout
		}
		work, cancel := context.WithTimeout(e.ctx, budget)
		c = &read{cancel: cancel, done: make(chan struct{})}
		e.calls[b] = c
		go func() {
			defer cancel()
			defer close(c.done)
			if b.holder == e.cfg.Self {
				c.graph, c.err = e.collect(work, b.run)
			} else {
				c.graph, c.err = e.fetch(work, b)
			}
		}()
	}
	c.users++
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		c.users--
		if c.users == 0 && e.calls[b] == c {
			// A partial entry can immediately upgrade to a directory-inclusive
			// result. Reuse the just-completed run without opening new peer calls.
			select {
			case <-c.done:
				if c.err == nil && b.holder == e.cfg.Self && !c.cached {
					c.cached = true
					time.AfterFunc(time.Second, func() {
						e.mu.Lock()
						defer e.mu.Unlock()
						if e.calls[b] == c {
							delete(e.calls, b)
						}
					})
				} else if !c.cached {
					delete(e.calls, b)
				}
			default:
				delete(e.calls, b)
				c.cancel()
			}
		}
	}()
	// A failed path can leave a remote RPC silent even after a new
	// collector is known. Release this reader so Get can resolve again.
	var changed <-chan time.Time
	if b.holder != e.cfg.Self {
		tick := time.NewTicker(pollInterval)
		defer tick.Stop()
		changed = tick.C
	}
	for {
		select {
		case <-ctx.Done():
			return mt.Graph{}, ctx.Err()
		case <-e.ctx.Done():
			return mt.Graph{}, unavailable
		case <-changed:
			if !e.active(b) {
				return mt.Graph{}, unavailable
			}
		case <-c.done:
			if !e.active(b) {
				return mt.Graph{}, unavailable
			}
			return c.graph, c.err
		}
	}
}

// An authenticated peer can restart on older software while its last
// signed collector run is still visible. Only the private collector RPC
// is missing. Let the entry resolve again within its existing budget.
func collectorError(err error) error {
	if status.Code(err) == codes.Unimplemented {
		return unavailable
	}
	return err
}

func (e *Engine) fetch(ctx context.Context, b binding) (mt.Graph, error) {
	req := &pb.CollectorRequest{ExpectedRun: b.run}
	for {
		frame, err := e.cfg.Peer.GetGraph(ctx, b.holder, req)
		if err != nil {
			return mt.Graph{}, collectorError(err)
		}
		g, err := decode(e.cfg.Self.Tenant(), meshid.Device{}, req.IncludeDirectory, frame)
		if err != nil {
			return mt.Graph{}, err
		}
		if req.IncludeDirectory {
			return g, nil
		}
		s := e.cfg.Snapshot()
		if s.Self != e.cfg.Self {
			return mt.Graph{}, unavailable
		}
		if decorate(&g, s) {
			return g, nil
		}
		// A partial directory cannot supply a complete external snapshot.
		req = &pb.CollectorRequest{ExpectedRun: b.run, IncludeDirectory: true}
	}
}

func decode(tenant meshid.Tenant, source meshid.Device, public bool, f *pb.TopologyFrame) (mt.Graph, error) {
	if f == nil || f.Snapshot != pb.TopologyFrame_SNAPSHOT_COMPLETE {
		return mt.Graph{}, wireError(mt.ErrInvalid)
	}
	g, complete, err := mt.NewDecoder(tenant, source, public).Apply(f)
	if err != nil {
		return mt.Graph{}, wireError(err)
	}
	if !complete {
		return mt.Graph{}, wireError(mt.ErrInvalid)
	}
	return g, nil
}

// decorate enriches only the current visible graph. A verified but now
// partitioned directory entry must not reappear merely because the lease lives.
func decorate(g *mt.Graph, s localmesh.NodeSnapshot) bool {
	directory := mt.Details(s, time.Now())
	g.Details = make(map[meshid.Device]mt.Detail, len(g.Reports))
	complete := true
	add := func(id meshid.Device) {
		d, ok := directory[id]
		if !ok {
			d.Unavailable = true
			complete = false
			g.Partial = true
		}
		g.Details[id] = d
	}
	for id, r := range g.Reports {
		add(id)
		if r.Status != mt.Current {
			g.Partial = true
		}
		for _, link := range r.Links {
			add(link.Peer)
			if _, ok := g.Reports[link.Peer]; !ok && !link.Peer.IsOperator() {
				g.Partial = true
			}
		}
	}
	return complete
}

// Membership is seeded only from live authenticated routes. A name inside
// another reporter's link set cannot make us dial a new destination.
func reporters(s localmesh.NodeSnapshot) ([]meshid.Device, bool, map[meshid.Device]localmesh.Manifest) {
	eligible := meshroles.Reachable(s, time.Now())
	peers := make([]meshid.Device, 0, len(eligible))
	for id := range eligible {
		if id != s.Self {
			peers = append(peers, id)
		}
	}
	slices.SortFunc(peers, meshid.Compare)
	return peers[:min(len(peers), maxReporters-1)], len(peers) >= maxReporters, eligible
}

func checkedReport(g mt.Graph, source meshid.Device, err error) mt.Report {
	if status.Code(err) == codes.Unimplemented {
		return mt.Report{Status: mt.Unsupported}
	}
	r, ok := g.Reports[source]
	if err != nil || !ok || len(g.Reports) != 1 {
		return mt.Report{Status: mt.Unavailable}
	}
	if len(r.Links) > maxLinksPerReporter {
		r.Links = slices.Clone(r.Links[:maxLinksPerReporter])
		r.Status = mt.Truncated
	}
	if g.Partial && r.Status == mt.Current {
		r.Status = mt.Truncated
	}
	return r
}

func (e *Engine) collect(ctx context.Context, run uint64) (mt.Graph, error) {
	s := e.cfg.Snapshot()
	if s.Self != e.cfg.Self {
		return mt.Graph{}, unavailable
	}
	peers, _, _ := reporters(s)
	results := make([]mt.Report, len(peers))
	for i := range results {
		results[i].Status = mt.Unavailable
	}
	var workers sync.WaitGroup
	jobs := make(chan int)
	for range min(maxParallel, len(peers)) {
		workers.Go(func() {
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				id := peers[i]
				call, cancel := context.WithTimeout(ctx, peerTimeout)
				f, err := e.cfg.Peer.GetDirectLinks(call, id, &pb.ReporterRequest{CollectorRun: run})
				cancel()
				var graph mt.Graph
				if err == nil {
					graph, err = decode(s.Self.Tenant(), id, false, f)
				}
				results[i] = checkedReport(graph, id, err)
			}
		})
	}
dispatch:
	for i := range peers {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(jobs)
	workers.Wait()
	// Collection can span several route changes. Reconcile the results
	// against a fresh view, dropping departed reporters and exposing new
	// peers as unavailable until a subsequent collection reads them.
	s = e.cfg.Snapshot()
	if s.Self != e.cfg.Self {
		return mt.Graph{}, unavailable
	}
	g := mt.Direct(s)
	current, partial, _ := reporters(s)
	g.Partial = partial
	for _, id := range current {
		if i, ok := slices.BinarySearchFunc(peers, id, meshid.Compare); ok {
			g.Reports[id] = results[i]
		} else {
			g.Reports[id] = mt.Report{Status: mt.Unavailable}
		}
	}
	decorate(&g, s)
	return g, nil
}
