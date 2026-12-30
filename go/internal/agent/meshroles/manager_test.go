package meshroles

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

const role = "example.worker.v1"

func device(idx byte) meshid.Device {
	tenant, _ := meshid.ParseTenant(uuid.Nil.String())
	return meshid.NewDevice(tenant, uuid.UUID{15: idx})
}

// Mirrored from service-protos/conformance/mesh-roles/vectors.json.
func TestVacancyScore(t *testing.T) {
	for n, want := range []string{"63a5e687710d4ad04f3ba062b13e40d13bed282f75cf1ae2ac3b11fdd64997b8",
		"d4ced8ce42867ab2dd8c33fd7e174ec270cfe9a5cba204bf2a2b04809a1061dd",
		"6831d761ce7af0378cbc13a8642ed00f76ca273df6bcf6c596a2290a9b0fe936"} {
		if got := fmt.Sprintf("%x", score(role, device(byte(n+1)))); got != want {
			t.Errorf("score %d = %s, want %s", n+1, got, want)
		}
	}
}

func snapshot(self meshid.Device, nodes map[meshid.Device]localmesh.RoleSet) localmesh.NodeSnapshot {
	s := localmesh.NodeSnapshot{Self: self, RouteAuthorizations: map[localmesh.RouteOrigin]bool{}, RouteProofs: map[localmesh.RouteOrigin]localmesh.RouteProof{}}
	now := time.Now()
	for d, offers := range nodes {
		id := d.UUID()[15]
		origin := localmesh.RouteOrigin{Prefix: netip.PrefixFrom(d.MeshAddress(), 128), RouterID: babel.RouterID(id), Seqno: 1}
		m := localmesh.Manifest{Device: d.UUID(), Route: &origin, Roles: maps.Clone(offers), AdmittedUntil: now.Add(time.Minute)}
		s.Devices = append(s.Devices, m)
		s.RouteProofs[origin] = localmesh.RouteProof{Principal: d.Principal(), Deadline: m.AdmittedUntil}
		s.RouteAuthorizations[origin] = true
		if d != self {
			r := babel.Route{Prefix: origin.Prefix, RouterID: origin.RouterID, Seqno: origin.Seqno, Link: babel.LinkID(id), Metric: 64}
			s.Routes = append(s.Routes, r)
			s.ForwardingRoutes = append(s.ForwardingRoutes, r)
		}
	}
	return s
}

func TestReachable(t *testing.T) {
	self, peer := device(1), device(2)
	s := snapshot(self, map[meshid.Device]localmesh.RoleSet{self: nil, peer: {role: 42}})
	now := time.Now()
	check := func(want bool) {
		t.Helper()
		if _, got := Reachable(s, now)[peer]; got != want {
			t.Fatalf("peer: got %v, want %v", got, want)
		}
	}
	check(true)
	routes := s.ForwardingRoutes
	s.ForwardingRoutes = nil
	check(false)
	s.ForwardingRoutes = routes
	r := s.Routes[0]
	origin := localmesh.RouteOrigin{Prefix: r.Prefix, RouterID: r.RouterID, Seqno: r.Seqno}
	proof := s.RouteProofs[origin]
	s.RouteProofs[origin] = localmesh.RouteProof{Principal: self.Principal(), Deadline: proof.Deadline}
	check(false)
	s.RouteProofs[origin] = proof
	s.RouteAuthorizations[origin] = false
	check(false)
	s.RouteAuthorizations[origin] = true
	i := 0
	if s.Devices[i].Device != peer.UUID() {
		i++
	}
	replacement := origin
	replacement.Seqno++
	s.Devices[i].Route = &replacement
	s.RouteAuthorizations[replacement] = true
	s.RouteProofs[replacement] = proof
	proof.Retained = true
	proof.Deadline = now.Add(time.Second)
	s.RouteProofs[origin] = proof
	check(true)
	now = proof.Deadline
	check(false)
	s.RouteProofs[origin] = s.RouteProofs[replacement]
	s.Devices[i].Owner = &localmesh.OperatorOwner{}
	check(false)
	s.Devices[i].Owner = nil
	s.Devices[i].AdmittedUntil = now
	check(false)
}

type fixture struct {
	mu          sync.Mutex
	self        meshid.Device
	nodes       map[meshid.Device]localmesh.RoleSet
	manager     *Manager
	reg         *Registration
	writes      []localmesh.RoleSet
	failPublish atomic.Bool
}

func newFixture(t *testing.T, ctx context.Context, h Handler, probe func(context.Context, meshid.Device, string, uint64) (bool, bool, error)) *fixture {
	t.Helper()
	f := &fixture{self: device(1), nodes: map[meshid.Device]localmesh.RoleSet{device(1): nil}}
	if probe == nil {
		probe = func(context.Context, meshid.Device, string, uint64) (bool, bool, error) {
			t.Error("unexpected probe")
			return false, false, nil
		}
	}
	f.manager = New(Config{Self: f.self, Probe: probe, Snapshot: func() localmesh.NodeSnapshot {
		f.mu.Lock()
		defer f.mu.Unlock()
		return snapshot(f.self, f.nodes)
	}, Publish: func(_ context.Context, set localmesh.RoleSet) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.failPublish.Load() && set[role] != 0 {
			return errors.New("cannot publish")
		}
		f.writes = append(f.writes, maps.Clone(set))
		if _, ok := f.nodes[f.self]; ok {
			f.nodes[f.self] = set
		}
		return nil
	}})
	var err error
	f.reg, err = f.manager.Register(role, h)
	if err != nil {
		t.Fatal(err)
	}
	go f.manager.Run(ctx)
	synctest.Wait()
	return f
}

func (f *fixture) update(id byte, run uint64) {
	f.mu.Lock()
	f.nodes[device(id)] = localmesh.RoleSet{role: run}
	f.mu.Unlock()
	f.manager.Notify()
	synctest.Wait()
}
func (f *fixture) remove(id byte) {
	f.mu.Lock()
	delete(f.nodes, device(id))
	f.mu.Unlock()
	f.manager.Notify()
	synctest.Wait()
}
func advance(d time.Duration) { time.Sleep(d); synctest.Wait() }

func TestStickyVacancyAndObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f := newFixture(t, ctx, Handler{}, nil)
		m := f.manager
		sub, stop := context.WithCancel(ctx)
		ch := m.Watch(sub, role)
		if v := <-ch; v.Reachable {
			t.Fatal(v)
		}
		f.update(2, 0)
		advance(discoveryDelay)
		if m.Lookup(role).Reachable {
			t.Fatal("rank slot skipped")
		}
		advance(slotSpacing)
		v := <-ch
		if !v.Reachable || v.Holder != f.self || v.Run == 0 || !m.Holds(role, f.self, v.Run) {
			t.Fatal(v)
		}
		f.update(3, 0)
		advance(time.Minute)
		if ready, mature := m.Confirm(role, v.Run); !ready || !mature || len(ch) != 0 || len(f.writes) != 2 {
			t.Fatalf("incumbent churn: %v", f.writes)
		}
		f.reg.SetEligible(false)
		if ready, _ := m.Confirm(role, v.Run); ready {
			t.Fatal("cancelled worker ready")
		}
		synctest.Wait()
		if (<-ch).Reachable {
			t.Fatal("withdrawal not observed")
		}
		f.update(2, 49)
		f.reg.SetEligible(true)
		synctest.Wait()
		if observed := <-ch; observed.Run != 49 || !m.Holds(role, device(2), 49) {
			t.Fatal(observed)
		}
		f.remove(2)
		if suspect := <-ch; suspect.Reachable || suspect.Run != 49 || m.Holds(role, device(2), 49) {
			t.Fatal(suspect)
		}
		advance(9 * time.Second)
		f.update(2, 49)
		if observed := <-ch; observed.Run != 49 || !observed.Reachable {
			t.Fatal(observed)
		}
		stop()
		synctest.Wait()
		if _, ok := <-ch; ok {
			t.Fatal("watch still open")
		}
		f.remove(3)
		f.remove(2)
		advance(lossGrace)
		if next := m.Lookup(role); next.Holder != f.self || next.Run == v.Run || next.Run == 0 {
			t.Fatal(next)
		}
		f.reg.Fail(v.Run)
		synctest.Wait()
		if !m.Lookup(role).Reachable {
			t.Fatal("late failure stopped replacement")
		}
		f.remove(1)
		if m.Lookup(role).Reachable {
			t.Fatal("leadership survived local authority loss")
		}
	})
}

func TestMergeStabilityAndStaleReplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := make(chan uint64, 5)
		release := make(chan struct{})
		f := newFixture(t, ctx, Handler{}, func(ctx context.Context, peer meshid.Device, name string, run uint64) (bool, bool, error) {
			if peer != device(2) || name != role {
				t.Error("bad probe target")
			}
			calls <- run
			switch run {
			case 11:
				<-release
				return true, true, nil
			case 12:
				return false, false, errors.New("partition")
			case 13:
				return false, false, nil
			case 14:
				return true, false, nil
			default:
				return true, true, nil
			}
		})
		advance(discoveryDelay + establishedAfter)
		m := f.manager
		active := m.Lookup(role)
		f.update(2, 10)
		advance(mergeDelay - time.Second)
		f.remove(2)
		if len(calls) != 0 || m.Lookup(role) != active {
			t.Fatal("bridge flap caused handoff")
		}
		f.update(2, 11)
		advance(mergeDelay)
		if <-calls != 11 {
			t.Fatal("wrong run")
		}
		f.update(2, 12)
		close(release)
		advance(mergeDelay)
		if <-calls != 12 || m.Lookup(role).Holder != f.self {
			t.Fatal("late or failed confirmation revoked live leader")
		}
		f.update(2, 13)
		advance(mergeDelay)
		if <-calls != 13 || m.Lookup(role) != active {
			t.Fatal("stale run was not suppressed")
		}
		f.update(2, 14)
		advance(mergeDelay)
		if <-calls != 14 || m.Lookup(role).Holder != f.self {
			t.Fatal("recent stand-in displaced established incumbent")
		}
		f.update(2, 15)
		advance(mergeDelay)
		if <-calls != 15 || m.Lookup(role).Holder != device(2) {
			t.Fatal("confirmed winner ignored")
		}
		if ready, _ := m.Confirm(role, active.Run); ready {
			t.Fatal("loser still confirmed")
		}
	})
}

func TestWorkerLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var starts, stops atomic.Int32
		f := newFixture(t, ctx, Handler{
			Start: func(life context.Context, n uint64) error {
				switch starts.Add(1) {
				case 1:
					return errors.New("unready")
				case 2:
					<-life.Done()
				}
				return nil
			},
			Stop: func(uint64) { stops.Add(1) },
		}, nil)
		advance(discoveryDelay)
		if stops.Load() != 1 || f.manager.Lookup(role).Reachable {
			t.Fatal("failed start claimed role")
		}
		advance(retryDelay + discoveryDelay + prepareTimeout)
		if starts.Load() != 2 || stops.Load() != 2 {
			t.Fatal("preparation watchdog failed")
		}
		f.failPublish.Store(true)
		advance(retryDelay + discoveryDelay)
		if starts.Load() != 3 || stops.Load() != 3 || f.manager.Lookup(role).Reachable {
			t.Fatal("publication failure left a worker")
		}
		f.failPublish.Store(false)
		advance(retryDelay + discoveryDelay)
		if !f.manager.Lookup(role).Reachable {
			t.Fatal("failed to retry")
		}
		f.reg.Close()
		f.reg.Close()
		synctest.Wait()
		if stops.Load() != 4 || len(f.nodes[f.self]) != 0 {
			t.Fatal("Close did not retire worker once")
		}
	})
}

func TestSuspectRechecksOnlyTheFailedBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var probes atomic.Int32
		f := newFixture(t, ctx, Handler{}, func(ctx context.Context, d meshid.Device, name string, run uint64) (bool, bool, error) {
			if name != role || d != device(2) || run != 10 {
				t.Error("wrong binding")
			}
			switch probes.Add(1) {
			case 1:
				return false, false, context.DeadlineExceeded
			case 2:
				return true, false, nil
			}
			return false, false, nil
		})
		f.update(2, 10)
		f.manager.Suspect(role, device(2), 11)
		f.manager.Suspect(role, device(3), 10)
		for range 10 {
			f.manager.Suspect(role, device(2), 10)
		}
		synctest.Wait()
		if probes.Load() != 1 || !f.manager.Holds(role, device(2), 10) {
			t.Fatal("failed probe churn")
		}
		advance(retryDelay)
		f.manager.Suspect(role, device(2), 10)
		synctest.Wait()
		if probes.Load() != 2 || !f.manager.Holds(role, device(2), 10) {
			t.Fatal("confirmed holder lost")
		}
		advance(retryDelay)
		f.manager.Suspect(role, device(2), 10)
		synctest.Wait()
		if probes.Load() != 3 || f.manager.Holds(role, device(2), 10) || f.manager.Lookup(role).Reachable {
			t.Fatal("disowned claim still selected")
		}
		f.update(2, 12)
		if v := f.manager.Lookup(role); v.Run != 12 || !v.Reachable {
			t.Fatal(v)
		}
	})
}

func TestIndependentEligibility(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f := newFixture(t, ctx, Handler{Accept: func(m localmesh.Manifest) bool { return m.Platform == localmesh.PlatformWendyOS }}, nil)
		if _, err := f.manager.Register(role, Handler{}); err == nil {
			t.Fatal("duplicate registration")
		}
		if _, err := f.manager.Register("invalid name", Handler{}); err == nil {
			t.Fatal("invalid role")
		}
		const other = "example.other.v1"
		reg, err := f.manager.Register(other, Handler{})
		if err != nil {
			t.Fatal(err)
		}
		reg.SetEligible(false)
		f.mu.Lock()
		f.nodes[device(2)] = localmesh.RoleSet{role: 22, other: 33}
		f.mu.Unlock()
		f.manager.Notify()
		advance(discoveryDelay)
		if v := f.manager.Lookup(role); v.Holder != f.self || v.Run == 0 || f.manager.Holds(role, device(2), 22) {
			t.Fatal(v)
		}
		if v := f.manager.Lookup(other); v.Run != 33 || !f.manager.Holds(other, device(2), 33) {
			t.Fatal(v)
		}
		if _, ok := f.nodes[f.self][other]; ok {
			t.Fatal("ineligible worker advertised")
		}
		local := f.manager.Lookup(role)
		f.reg.Fail(local.Run)
		synctest.Wait()
		if f.manager.Lookup(role).Reachable {
			t.Fatal("failed worker still selected")
		}
		if v := f.manager.Lookup(other); v.Run != 33 || !v.Reachable {
			t.Fatal(v)
		}
	})
}

// A peer can deny an obsolete claim before its replacement manifest arrives.
// Changing our own registration must not bring that dead worker back to life.
func TestDisownedMergeClaimCannotBlockReacquisition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f := newFixture(t, ctx, Handler{}, func(context.Context, meshid.Device, string, uint64) (bool, bool, error) {
			return false, false, nil
		})
		advance(discoveryDelay)
		before := f.manager.Lookup(role)
		f.update(2, 42)
		advance(mergeDelay)
		if f.manager.Holds(role, device(2), 42) || f.manager.Lookup(role) != before {
			t.Fatal("merge did not suppress denied run")
		}
		f.reg.SetEligible(false)
		synctest.Wait()
		if v := f.manager.Lookup(role); v.Reachable || f.manager.Holds(role, device(2), 42) {
			t.Fatalf("withdrawal restored stale binding: %+v", v)
		}
		f.reg.SetEligible(true)
		advance(discoveryDelay)
		if v := f.manager.Lookup(role); v.Holder != f.self || v.Run == before.Run {
			t.Fatalf("denied claim blocked new local worker: %+v", v)
		}
		f.reg.SetEligible(false)
		f.update(2, 43)
		if v := f.manager.Lookup(role); v.Run != 43 || !v.Reachable {
			t.Fatalf("new remote worker suppressed: %+v", v)
		}
	})
}

func TestWatchDoesNotDeliverOldLeaderAfterShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f := newFixture(t, ctx, Handler{}, nil)
		advance(discoveryDelay)
		sub, unsubscribe := context.WithCancel(t.Context())
		defer unsubscribe()
		ch := f.manager.Watch(sub, role)
		stopped := f.manager.Watch(t.Context(), role)
		if !f.manager.Lookup(role).Reachable {
			t.Fatal("worker not ready")
		}
		unsubscribe()
		synctest.Wait()
		cancel()
		synctest.Wait()
		for _, ch := range []<-chan View{ch, stopped} {
			if v, ok := <-ch; ok {
				t.Errorf("got a retired binding after shutdown: %+v", v)
			}
		}
	})
}
