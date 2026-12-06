package robotinteraction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/production/robotspatial"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

type pairFunc func(context.Context, string, string) (robotspatial.Pair, error)

func (f pairFunc) QueryPair(ctx context.Context, a, b string) (robotspatial.Pair, error) {
	return f(ctx, a, b)
}

type fixture struct {
	now, sample       time.Time
	requester, helper []float64
	generation        uint64
	records           map[EvidenceRef]VerifiedEvidence
	denied            map[EvidenceRef]bool
	pairHook          func(*robotspatial.Pair)
	reads             int
}

func hash(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func (f *fixture) clock(context.Context) (robotspatial.Clock, error) {
	return robotspatial.Clock{SampleTime: f.sample, SampleClockDomain: "simulation:room", PhysicalEarliest: f.now, PhysicalLatest: f.now, ServerBootID: "boot-1", DeploymentGeneration: f.generation}, nil
}
func (f *fixture) pose(id string, xyz []float64) robotspatial.Position {
	o := spatialrecord.Observation{Version: 1, Kind: "pose", RobotID: id, RunID: "room", SimulationEpoch: 1, SimulationNS: f.sample.Sub(time.Unix(1700000000, 0)).Nanoseconds(), SimulationAnchorUnixNS: time.Unix(1700000000, 0).UnixNano(), CapturedUnixNS: f.now.UnixNano(), Frame: robotspatial.Frame{ID: "room-enu", Revision: "1"}, Axes: spatialrecord.Axes, BlueprintSHA256: hash("room"), Method: "lidar-geometry", ConfidenceMeaning: spatialrecord.ConfidenceMeaning, Quality: .9, PositionM: append([]float64(nil), xyz...), QuaternionWXYZ: []float64{1, 0, 0, 0}, Covariance: make([]float64, 36), Evidence: []spatialrecord.Evidence{{RecordID: "sensor/" + id, SHA256: hash(id), MediaType: "application/json", Size: 200}}}
	for i := 0; i < 6; i++ {
		o.Covariance[i*6+i] = .0001
	}
	return robotspatial.Position{RobotID: id, Observation: o, RecordSHA256: hash(fmt.Sprint(id, f.sample)), EnvelopeSHA256: hash("envelope/" + id), SampleValidUntil: f.sample.Add(4 * time.Second), PhysicalValidUntil: f.now.Add(4 * time.Second)}
}
func (f *fixture) pair(_ context.Context, a, b string) (robotspatial.Pair, error) {
	f.reads++
	c, _ := f.clock(context.Background())
	p := robotspatial.Pair{Requester: f.pose(a, f.requester), Helper: f.pose(b, f.helper), Clock: c}
	for i := 0; i < 3; i++ {
		p.Relative.PositionCovariance[i*3+i] = .0004
	}
	if f.pairHook != nil {
		f.pairHook(&p)
	}
	return p, nil
}
func (f *fixture) verify(_ context.Context, actor string, ref EvidenceRef) (VerifiedEvidence, error) {
	e, ok := f.records[ref]
	if !ok || f.denied[ref] || e.RobotID != actor {
		return VerifiedEvidence{}, ErrUnavailable
	}
	return e, nil
}
func (f *fixture) advance(d time.Duration) { f.now = f.now.Add(d); f.sample = f.sample.Add(d) }
func setup(t *testing.T, grippers bool) (*fixture, *Manager, Request) {
	t.Helper()
	f := &fixture{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC), sample: time.Unix(1700000001, 0), requester: []float64{0, 0, 0}, helper: []float64{4, 0, 0}, generation: 3, records: map[EvidenceRef]VerifiedEvidence{}, denied: map[EvidenceRef]bool{}}
	caps := []RobotCapabilities{{RobotID: "requester", Navigate: true, BodyRadiusM: .2, HelpSkills: []string{"rendezvous"}}, {RobotID: "helper", Navigate: true, BodyRadiusM: .2, HelpSkills: []string{"rendezvous"}}}
	if grippers {
		for i := range caps {
			caps[i].Gripper = true
			caps[i].ReachM = .8
			caps[i].MaxPayloadKG = 1
		}
	}
	m, e := New(Config{Generation: "mission-1", ExpiresAt: f.now.Add(2 * time.Minute), Robots: caps, Positions: pairFunc(f.pair), Clock: f.clock, VerifyEvidence: f.verify})
	if e != nil {
		t.Fatal(e)
	}
	r := Request{Version: 1, ID: "help-1", FromID: "requester", ToID: "helper", Kind: Help, HelpSkill: "rendezvous", Generation: "mission-1", IssuedUnixNS: f.now.UnixNano(), ExpiresUnixNS: f.now.Add(time.Minute).UnixNano(), MaxTravelM: 10, StandoffM: .8}
	return f, m, r
}
func begin(t *testing.T, m *Manager, r Request) State {
	t.Helper()
	ctx := context.Background()
	if s, e := m.Offer(ctx, r.FromID, r); e != nil || s.Phase != Offered {
		t.Fatalf("offer: %+v %v", s, e)
	}
	if s, e := m.Accept(ctx, r.ToID, r.ID); e != nil || s.Phase != Accepted {
		t.Fatalf("accept: %+v %v", s, e)
	}
	s, e := m.Plan(ctx, r.ToID, r.ID)
	if e != nil {
		t.Fatal(e)
	}
	return s
}
func (f *fixture) evidence(r Request, actor, kind string, held bool) EvidenceRef {
	ref := EvidenceRef{RecordID: fmt.Sprintf("%s/%s/%d", actor, kind, len(f.records)), SHA256: hash(fmt.Sprintf("%s/%s/%d", actor, kind, len(f.records)))}
	f.records[ref] = VerifiedEvidence{Ref: ref, RobotID: actor, RequestID: r.ID, Generation: r.Generation, ObjectID: r.ObjectID, Kind: kind, CapturedAt: f.now, ValidUntil: f.now.Add(time.Second), Stationary: true, GripperReady: true, ObjectHeld: held}
	return ref
}
func ready(t *testing.T, f *fixture, m *Manager, r Request) (EvidenceRef, EvidenceRef) {
	t.Helper()
	f.helper = []float64{.8, 0, 0}
	a := f.evidence(r, r.FromID, "ready", r.Kind == Handoff)
	b := f.evidence(r, r.ToID, "ready", false)
	if s, e := m.Ready(context.Background(), r.FromID, r.ID, a); e != nil || s.Phase != Waiting {
		t.Fatalf("first ready %+v %v", s, e)
	}
	if s, e := m.Ready(context.Background(), r.ToID, r.ID, b); e != nil || s.Phase != RendezvousReady {
		t.Fatalf("second ready %+v %v", s, e)
	}
	return a, b
}

func TestRendezvousTracksMeasuredPeerAndPreservesOriginalDeadline(t *testing.T) {
	f, m, r := setup(t, false)
	f.requester = []float64{10, 3, 0}
	f.helper = []float64{14, 3, 0}
	s := begin(t, m, r)
	if s.Goal.PositionM != [3]float64{10.8, 3, 0} || s.Phase != Approaching || s.CustodyRobotID != "" {
		t.Fatalf("unexpected goal %+v", s)
	}
	f.advance(100 * time.Millisecond)
	f.requester[0] = 12
	s, e := m.Plan(context.Background(), r.ToID, r.ID)
	if e != nil || s.Goal.PositionM != [3]float64{12.8, 3, 0} || f.reads != 2 {
		t.Fatalf("did not reread moved peer %+v %v", s, e)
	}
	s.Goal.PositionM[0] = -100
	s, e = m.Status(context.Background(), r.FromID, r.ID)
	if e != nil || s.Goal.PositionM[0] != 12.8 {
		t.Fatal("state alias escaped", s, e)
	}
	if s.Request.ExpiresUnixNS != r.ExpiresUnixNS {
		t.Fatal("deadline renewed")
	}
}

func TestCapabilityIdentityAndReplayRefusals(t *testing.T) {
	_, m, r := setup(t, false)
	ctx := context.Background()
	if _, e := m.Offer(ctx, "helper", r); !errors.Is(e, ErrRefused) {
		t.Fatal("spoof accepted", e)
	}
	r.Kind = Handoff
	r.HelpSkill = ""
	r.ObjectID = "can-42"
	r.ObjectMassKG = .2
	s, e := m.Offer(ctx, r.FromID, r)
	if e != nil || s.Phase != Rejected || s.Reason != "gripper capability missing" {
		t.Fatalf("Go2 faked a gripper %+v %v", s, e)
	}
	if _, e = m.Accept(ctx, r.ToID, r.ID); !errors.Is(e, ErrRefused) {
		t.Fatal("rejected handoff accepted", e)
	}
	r.ObjectID = "can-43"
	if _, e = m.Offer(ctx, r.FromID, r); !errors.Is(e, ErrConflict) {
		t.Fatal("request ID reused", e)
	}
	r.ID = "unknown-skill"
	r.Kind = Help
	r.HelpSkill = "lift"
	r.ObjectID = ""
	r.ObjectMassKG = 0
	s, e = m.Offer(ctx, r.FromID, r)
	if e != nil || s.Phase != Rejected {
		t.Fatal("unsupported skill accepted", s, e)
	}
}

func TestPoseBoundariesCannotProduceGoal(t *testing.T) {
	cases := map[string]func(*robotspatial.Pair){
		"wrong robot":             func(p *robotspatial.Pair) { p.Helper.RobotID = "other" },
		"different frame":         func(p *robotspatial.Pair) { p.Helper.Observation.Frame.Revision = "2" },
		"different epoch":         func(p *robotspatial.Pair) { p.Helper.Observation.SimulationEpoch++ },
		"different map":           func(p *robotspatial.Pair) { p.Helper.Observation.BlueprintSHA256 = hash("other") },
		"physical expiry":         func(p *robotspatial.Pair) { p.Helper.PhysicalValidUntil = p.Clock.PhysicalLatest },
		"sample expiry":           func(p *robotspatial.Pair) { p.Helper.SampleValidUntil = p.Clock.SampleTime },
		"renewed physical lease":  func(p *robotspatial.Pair) { p.Helper.PhysicalValidUntil = p.Clock.PhysicalLatest.Add(time.Minute) },
		"skew":                    func(p *robotspatial.Pair) { p.Helper.Observation.SimulationNS -= int64(time.Second) },
		"understated uncertainty": func(p *robotspatial.Pair) { p.Relative.PositionCovariance[0] = 0 },
		"nan uncertainty":         func(p *robotspatial.Pair) { p.Relative.PositionCovariance[0] = math.NaN() },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f, m, r := setup(t, false)
			f.pairHook = mutate
			ctx := context.Background()
			m.Offer(ctx, r.FromID, r)
			m.Accept(ctx, r.ToID, r.ID)
			if s, e := m.Plan(ctx, r.ToID, r.ID); e == nil || s.Goal != nil {
				t.Fatalf("invalid pose produced goal %+v %v", s, e)
			}
		})
	}
}

func TestExpiryTravelAndWorldGeneration(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		f, m, r := setup(t, false)
		begin(t, m, r)
		f.advance(time.Minute)
		s, e := m.Status(context.Background(), r.FromID, r.ID)
		if e != nil || s.Phase != Expired || s.Goal != nil {
			t.Fatal(s, e)
		}
		if _, e = m.Plan(context.Background(), r.ToID, r.ID); !errors.Is(e, ErrRefused) {
			t.Fatal(e)
		}
	})
	t.Run("travel", func(t *testing.T) {
		f, m, r := setup(t, false)
		r.MaxTravelM = 4
		begin(t, m, r)
		f.advance(time.Second)
		f.helper[0] = 20
		if _, e := m.Plan(context.Background(), r.ToID, r.ID); !errors.Is(e, ErrRefused) {
			t.Fatal("travel not bounded", e)
		}
	})
	t.Run("boot generation", func(t *testing.T) {
		f, m, r := setup(t, false)
		begin(t, m, r)
		f.generation++
		if _, e := m.Plan(context.Background(), r.ToID, r.ID); !errors.Is(e, ErrStopped) {
			t.Fatal(e)
		}
		f.generation--
		if _, e := m.Offer(context.Background(), r.FromID, r); !errors.Is(e, ErrStopped) {
			t.Fatal("revived old generation", e)
		}
	})
	t.Run("regressing clock", func(t *testing.T) {
		f, m, r := setup(t, false)
		begin(t, m, r)
		f.advance(-time.Second)
		if _, e := m.Plan(context.Background(), r.ToID, r.ID); !errors.Is(e, ErrUnavailable) {
			t.Fatal(e)
		}
	})
}

func TestStopDoesNotWaitForReadAndRejectsLatePlan(t *testing.T) {
	_, m, r := setup(t, false)
	begin(t, m, r)
	entered, release := make(chan struct{}), make(chan struct{})
	original := m.config.Positions
	m.config.Positions = pairFunc(func(ctx context.Context, a, b string) (robotspatial.Pair, error) {
		close(entered)
		<-release
		return original.QueryPair(ctx, a, b)
	})
	done := make(chan error, 1)
	go func() { _, e := m.Plan(context.Background(), r.ToID, r.ID); done <- e }()
	<-entered
	stopped := make(chan struct{})
	go func() { m.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop waited on external position read")
	}
	close(release)
	if e := <-done; !errors.Is(e, ErrStopped) {
		t.Fatal("late plan survived Stop", e)
	}
	s, e := m.Status(context.Background(), r.FromID, r.ID)
	if e != nil || s.Phase != Canceled || s.Goal != nil {
		t.Fatal(s, e)
	}
}

func TestHandoffRequiresReciprocalReadyAcquisitionAndIndependentRelease(t *testing.T) {
	f, m, r := setup(t, true)
	r.Kind = Handoff
	r.HelpSkill = ""
	r.ObjectID = "can-42"
	r.ObjectMassKG = .2
	begin(t, m, r)
	f.helper[0] = .8
	a := f.evidence(r, r.ToID, "acquired", true)
	if _, e := m.Confirm(context.Background(), r.ToID, r.ID, a); !errors.Is(e, ErrRefused) {
		t.Fatal("nearby means handed over", e)
	}
	ready(t, f, m, r)
	rel := f.evidence(r, r.FromID, "released", false)
	if _, e := m.Confirm(context.Background(), r.FromID, r.ID, rel); !errors.Is(e, ErrRefused) {
		t.Fatal("release before acquisition", e)
	}
	s, e := m.Confirm(context.Background(), r.ToID, r.ID, a)
	if e != nil || s.Phase != Acquired || s.CustodyRobotID != "" {
		t.Fatal(s, e)
	}
	s, e = m.Confirm(context.Background(), r.FromID, r.ID, rel)
	if e != nil || s.Phase != Completed || s.CustodyRobotID != r.ToID || s.Acquisition == nil || s.Release == nil {
		t.Fatal(s, e)
	}
}

func TestEvidenceCannotBeSpoofedRenewedOrUsedAfterRevocation(t *testing.T) {
	for _, kind := range []string{"revoked readiness", "mutated readiness", "expired readiness", "wrong object", "wrong actor", "wrong generation", "no verifier"} {
		t.Run(kind, func(t *testing.T) {
			f, m, r := setup(t, true)
			r.Kind = Handoff
			r.HelpSkill = ""
			r.ObjectID = "can"
			r.ObjectMassKG = .2
			begin(t, m, r)
			a, _ := ready(t, f, m, r)
			ref := f.evidence(r, r.ToID, "acquired", true)
			switch kind {
			case "revoked readiness":
				f.denied[a] = true
			case "mutated readiness":
				e := f.records[a]
				e.ValidUntil = e.ValidUntil.Add(time.Millisecond)
				f.records[a] = e
			case "expired readiness":
				f.advance(time.Second)
			case "wrong object":
				e := f.records[ref]
				e.ObjectID = "other"
				f.records[ref] = e
			case "wrong actor":
				e := f.records[ref]
				e.RobotID = r.FromID
				f.records[ref] = e
			case "wrong generation":
				e := f.records[ref]
				e.Generation = "previous"
				f.records[ref] = e
			case "no verifier":
				m.config.VerifyEvidence = nil
			}
			if s, e := m.Confirm(context.Background(), r.ToID, r.ID, ref); e == nil || s.CustodyRobotID != "" {
				t.Fatal("invalid evidence accepted", s, e)
			}
		})
	}
	t.Run("revoked acquisition", func(t *testing.T) {
		f, m, r := setup(t, true)
		r.Kind = Handoff
		r.HelpSkill = ""
		r.ObjectID = "can"
		r.ObjectMassKG = .2
		begin(t, m, r)
		ready(t, f, m, r)
		a := f.evidence(r, r.ToID, "acquired", true)
		if _, e := m.Confirm(context.Background(), r.ToID, r.ID, a); e != nil {
			t.Fatal(e)
		}
		f.denied[a] = true
		rel := f.evidence(r, r.FromID, "released", false)
		if _, e := m.Confirm(context.Background(), r.FromID, r.ID, rel); e == nil {
			t.Fatal("revoked acquisition completed")
		}
	})
}

func TestHelpRequiresExplicitEvidenceAfterArrival(t *testing.T) {
	f, m, r := setup(t, false)
	begin(t, m, r)
	ready(t, f, m, r)
	s, e := m.Status(context.Background(), r.ToID, r.ID)
	if e != nil || s.Phase != RendezvousReady || s.A2AState() == "TASK_STATE_COMPLETED" {
		t.Fatal(s, e)
	}
	ref := f.evidence(r, r.ToID, "help_completed", false)
	s, e = m.Confirm(context.Background(), r.ToID, r.ID, ref)
	if e != nil || s.Phase != Completed || s.CustodyRobotID != "" {
		t.Fatal(s, e)
	}
}

func TestStopDuringEvidenceVerificationCannotCompleteCustody(t *testing.T) {
	f, m, r := setup(t, true)
	r.Kind = Handoff
	r.HelpSkill = ""
	r.ObjectID = "can"
	r.ObjectMassKG = .2
	begin(t, m, r)
	ready(t, f, m, r)
	a := f.evidence(r, r.ToID, "acquired", true)
	if _, e := m.Confirm(context.Background(), r.ToID, r.ID, a); e != nil {
		t.Fatal(e)
	}
	rel := f.evidence(r, r.FromID, "released", false)
	entered, release := make(chan struct{}), make(chan struct{})
	original := m.config.VerifyEvidence
	m.config.VerifyEvidence = func(ctx context.Context, actor string, ref EvidenceRef) (VerifiedEvidence, error) {
		if ref == rel {
			close(entered)
			<-release
		}
		return original(ctx, actor, ref)
	}
	done := make(chan error, 1)
	go func() { _, e := m.Confirm(context.Background(), r.FromID, r.ID, rel); done <- e }()
	<-entered
	m.Stop()
	close(release)
	if e := <-done; !errors.Is(e, ErrStopped) {
		t.Fatal("late evidence completed stopped handoff", e)
	}
	s, e := m.Status(context.Background(), r.FromID, r.ID)
	if e != nil || s.Phase != Canceled || s.CustodyRobotID != "" || s.Release != nil {
		t.Fatal(s, e)
	}
}

func TestStrictA2AEncoding(t *testing.T) {
	_, _, r := setup(t, false)
	wire, e := EncodeA2A(context.Background(), r)
	if e != nil {
		t.Fatal(e)
	}
	decoded, e := DecodePrompt(wire.Message.Parts[0].Text)
	if e != nil || decoded != r {
		t.Fatal(decoded, e)
	}
	for _, raw := range []string{strings.Replace(wire.Message.Parts[0].Text, "\"version\":1", "\"version\":1,\"version\":1", 1), strings.Replace(wire.Message.Parts[0].Text, "\"version\":1", "\"Version\":1", 1), wire.Message.Parts[0].Text + "{}", strings.Replace(wire.Message.Parts[0].Text, "\"version\":1", "\"version\":1,\"target\":[1,2,3]", 1)} {
		if _, e := DecodePrompt(raw); e == nil {
			t.Fatal("ambiguous command accepted", raw)
		}
	}
}
