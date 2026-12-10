package robotspatial

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
	appv1 "github.com/wendylabsinc/wendy/go/world/production/api/world/app/v1"
	"github.com/wendylabsinc/wendy/go/world/production/internal/testidentity"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
	"github.com/wendylabsinc/wendy/go/world/production/trustedtime"
	"github.com/wendylabsinc/wendy/go/world/production/wendycert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fixture struct {
	appv1.WorldAppServiceClient
	cfg        Config
	physical   trustedtime.Interval
	sample     time.Time
	publishers map[Source]*serviceorigin.Publisher
	records    map[Source][][]byte
	queries    int
	denyAt     int
	generation uint64
	clockHook  func()
}

func (f *fixture) Now() (trustedtime.Interval, error) { return f.physical, nil }
func (f *fixture) Clock(_ context.Context, q *appv1.ClockRequest, _ ...grpc.CallOption) (*appv1.ClockReply, error) {
	if f.clockHook != nil {
		f.clockHook()
	}
	return &appv1.ClockReply{Nonce: bytes.Clone(q.Nonce), Physical: &appv1.PhysicalClock{EarliestUnixNs: f.physical.Earliest.UnixNano(), LatestUnixNs: f.physical.Latest.UnixNano(), BootId: f.physical.BootID, MonotonicNs: int64(f.physical.Monotonic), Source: f.physical.Source}, Tenant: f.cfg.Tenant, Site: f.cfg.Site, Device: f.cfg.Device, App: f.cfg.App, Service: f.cfg.Service, ExecutionDomain: "simulation", DeploymentGeneration: f.generation, ServerBootId: strings.Repeat("d", 32), SampleClockDomain: spatialrecord.ClockDomain(f.cfg.RunID), SampleUnixNs: f.sample.UnixNano()}, nil
}
func (f *fixture) PhysicalClock(ctx context.Context, q *appv1.ClockRequest, opts ...grpc.CallOption) (*appv1.PhysicalClockReply, error) {
	r, e := f.Clock(ctx, q, opts...)
	if e != nil {
		return nil, e
	}
	return &appv1.PhysicalClockReply{Nonce: r.Nonce, Physical: r.Physical, Tenant: r.Tenant, Site: r.Site, Device: r.Device, App: r.App, Service: r.Service, ExecutionDomain: r.ExecutionDomain, DeploymentGeneration: r.DeploymentGeneration, ServerBootId: r.ServerBootId}, nil
}
func (f *fixture) Query(_ context.Context, q *appv1.QueryRequest, _ ...grpc.CallOption) (*appv1.QueryReply, error) {
	f.queries++
	if f.denyAt > 0 && f.queries >= f.denyAt {
		return nil, status.Error(codes.PermissionDenied, "revoked")
	}
	if len(q.Sources) != 1 || q.Sources[0].ComponentType != spatialrecord.ComponentType {
		return nil, status.Error(codes.InvalidArgument, "wrong exact selector")
	}
	s := q.Sources[0]
	r := &appv1.QueryReply{}
	for _, raw := range f.records[Source{Device: s.Device, App: s.App, Service: s.Service, Stream: s.Stream}] {
		r.SignedRecordJson = append(r.SignedRecordJson, bytes.Clone(raw))
	}
	return r, nil
}
func setup(t *testing.T, shared bool) (*fixture, *Session) {
	t.Helper()
	physical := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	device := "spiffe://wendy.sh/tenant/" + testidentity.Tenant + "/device/22222222-2222-4222-8222-222222222222"
	id := testidentity.NewWith(t, physical, device)
	a := Source{Device: device, App: "com.example.sensors", Service: "ground", Stream: "spatial"}
	b := a
	if !shared {
		b.Service = "helper"
	}
	c := Config{Tenant: id.Tenant, Site: "office", Device: device, App: "com.example.reader", Service: "reader", ExpectedGeneration: 1, RootsDER: [][]byte{id.RootDER}, RunID: "cooperation", SimulationEpoch: 2, SimulationAnchorUnixNS: time.Unix(1700000000, 0).UnixNano(), Frame: Frame{ID: "office-enu", Revision: "survey-1"}, BlueprintSHA256: strings.Repeat("a", 64), Robots: []CommissionedRobot{{RobotID: "requester", Source: a}, {RobotID: "helper", Source: b}}}
	f := &fixture{cfg: c, physical: trustedtime.Interval{Earliest: physical, Latest: physical.Add(time.Millisecond), BootID: "test", Monotonic: time.Second, Domain: "physical", Authenticated: true, Source: "test"}, sample: time.Unix(0, c.SimulationAnchorUnixNS).Add(time.Second), publishers: map[Source]*serviceorigin.Publisher{}, records: map[Source][][]byte{}, generation: 1}
	certs, err := wendycert.NewDevice(wendycert.Config{Tenant: id.Tenant, Roots: [][]byte{id.RootDER}})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range c.Robots {
		if f.publishers[r.Source] != nil {
			continue
		}
		p, err := serviceorigin.NewPublisher(serviceorigin.PublisherConfig{Scope: serviceorigin.Scope{Tenant: c.Tenant, Site: c.Site, Device: device, App: r.Source.App, Service: r.Source.Service, DeploymentGeneration: 4, ExecutionDomain: "simulation", Publish: []serviceorigin.PublishScope{{ComponentType: spatialrecord.ComponentType, Stream: r.Source.Stream}}}, Epoch: 17, Lifetime: 5 * time.Minute, Clock: f, Certificates: certs, ChainDER: id.ChainDER, DeviceKey: id.Key})
		if err != nil {
			t.Fatal(err)
		}
		f.publishers[r.Source] = p
		t.Cleanup(func() { p.Close() })
	}
	s, err := New(c, f)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return f, s
}
func (f *fixture) pose(id string) spatialrecord.Observation {
	o := spatialrecord.Observation{Version: 1, Kind: "pose", RobotID: id, RunID: f.cfg.RunID, SimulationEpoch: f.cfg.SimulationEpoch, SimulationNS: f.sample.UnixNano() - f.cfg.SimulationAnchorUnixNS, SimulationAnchorUnixNS: f.cfg.SimulationAnchorUnixNS, CapturedUnixNS: f.physical.Earliest.UnixNano(), Frame: f.cfg.Frame, Axes: spatialrecord.Axes, BlueprintSHA256: f.cfg.BlueprintSHA256, Method: "lidar-geometry", ConfidenceMeaning: spatialrecord.ConfidenceMeaning, Quality: .8, PositionM: []float64{1, 2, 0}, QuaternionWXYZ: []float64{1, 0, 0, 0}, Covariance: make([]float64, 36), Evidence: []spatialrecord.Evidence{{RecordID: "input/" + id, SHA256: strings.Repeat("b", 64), MediaType: "application/json", Size: 200}}}
	if id == "helper" {
		o.PositionM = []float64{4, 6, 0}
	}
	for i := 0; i < 6; i++ {
		o.Covariance[i*6+i] = .01
	}
	return o
}
func (f *fixture) publish(t *testing.T, id string, mutate func(*spatialrecord.Observation)) []byte {
	t.Helper()
	o := f.pose(id)
	if mutate != nil {
		mutate(&o)
	}
	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	var source Source
	for _, r := range f.cfg.Robots {
		if r.RobotID == id {
			source = r.Source
		}
	}
	p := serviceorigin.PublishRequest{Entity: o.RobotID + "/" + o.Kind, ComponentType: spatialrecord.ComponentType, Stream: source.Stream, Frame: o.Frame, Timing: world.Timing{SampleTime: o.SampleTime(), ClockDomain: spatialrecord.ClockDomain(o.RunID), ErrorKnown: true, ErrorBound: time.Millisecond}, TTL: 2 * time.Second, Payload: raw, Provenance: world.Provenance{Origin: world.Inferred, AppVersion: spatialrecord.AppVersion, ModelID: o.Method, ModelVersion: "1", Inputs: []world.Input{{ID: o.Evidence[0].RecordID, Origin: world.Simulated, Simulation: &world.SimulationContext{RunID: o.RunID, ScenarioVersion: "1", ClockDomain: spatialrecord.ClockDomain(o.RunID)}}}}}
	signed, err := f.publishers[source].Publish(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	f.records[source] = append(f.records[source], raw)
	return raw
}

func TestFreshVerifiedPairKeepsExactOriginalsAndQueriesAgain(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "separate-sources", true: "shared-source"}[shared], func(t *testing.T) {
			f, s := setup(t, shared)
			a := f.publish(t, "requester", nil)
			b := f.publish(t, "helper", nil)
			p, err := s.QueryPair(context.Background(), "requester", "helper")
			if err != nil {
				t.Fatal(err)
			}
			if p.Relative.DeltaENU != [3]float64{3, 4, 0} || p.Relative.DistanceM != 5 || math.Abs(p.Relative.PositionCovariance[0]-.04) > 1e-12 || p.Relative.DistanceVarianceBoundM2 == nil || math.Abs(*p.Relative.DistanceVarianceBoundM2-.12) > 1e-12 {
				t.Fatalf("bad relative estimate %+v", p.Relative)
			}
			if !bytes.Equal(p.Requester.EnvelopeJSON, a) || !bytes.Equal(p.Helper.EnvelopeJSON, b) || p.Requester.Source != f.cfg.Robots[0].Source || p.Requester.Observation.CapturedUnixNS != f.physical.Earliest.UnixNano() {
				t.Fatal("original/source changed")
			}
			if !p.Helper.PhysicalValidUntil.Equal(f.physical.Earliest.Add(1999 * time.Millisecond)) {
				t.Fatal("physical deadline refreshed")
			}
			before := f.queries
			near, err := s.Nearby(context.Background(), "requester", 6)
			if err != nil || len(near.Neighbors) != 1 || f.queries <= before {
				t.Fatal("nearby did not re-query", err)
			}
			f.denyAt = f.queries + 2 // authoritative callback fails after discovery.
			if p, err := s.QueryPair(context.Background(), "requester", "helper"); !errors.Is(err, ErrRefused) || p.Helper.RobotID != "" {
				t.Fatal("cached pose survived revocation", err)
			}
		})
	}
}

func TestStaleSamplesAndPausedSimulationLoseAvailability(t *testing.T) {
	for _, domain := range []string{"sample", "physical", "final-clock"} {
		t.Run(domain, func(t *testing.T) {
			f, s := setup(t, true)
			f.publish(t, "requester", nil)
			f.publish(t, "helper", nil)
			if _, err := s.QueryPair(context.Background(), "requester", "helper"); err != nil {
				t.Fatal(err)
			}
			switch domain {
			case "sample":
				f.sample = f.sample.Add(2 * time.Second)
			case "physical":
				f.physical.Earliest = f.physical.Earliest.Add(2 * time.Second)
				f.physical.Latest = f.physical.Latest.Add(2 * time.Second)
			case "final-clock":
				// The final outer clock after the source read must cap both poses.
				calls := 0
				f.clockHook = func() {
					calls++
					if calls == 6 {
						f.physical.Earliest = f.physical.Earliest.Add(2 * time.Second)
						f.physical.Latest = f.physical.Latest.Add(2 * time.Second)
					}
				}
			}
			got, err := s.List(context.Background())
			if err != nil || len(got.Positions) != 0 || len(got.Unavailable) != 2 {
				t.Fatalf("stale estimate usable: %+v %v", got, err)
			}
		})
	}
}

func TestCommissioningFrameAndUncertaintyRefusals(t *testing.T) {
	cases := map[string]func(*spatialrecord.Observation){
		"impersonation":         func(o *spatialrecord.Observation) { o.RobotID = "uncommissioned" },
		"wrong-source":          func(o *spatialrecord.Observation) { o.RobotID = "helper" },
		"run":                   func(o *spatialrecord.Observation) { o.RunID = "other" },
		"epoch":                 func(o *spatialrecord.Observation) { o.SimulationEpoch++ },
		"anchor":                func(o *spatialrecord.Observation) { o.SimulationAnchorUnixNS++ },
		"frame-revision":        func(o *spatialrecord.Observation) { o.Frame.Revision = "v2" },
		"map":                   func(o *spatialrecord.Observation) { o.BlueprintSHA256 = strings.Repeat("c", 64) },
		"unknown-covariance":    func(o *spatialrecord.Observation) { o.Covariance = make([]float64, 36) },
		"indefinite-covariance": func(o *spatialrecord.Observation) { o.Covariance[1] = 1; o.Covariance[6] = 1 },
		"future-capture":        func(o *spatialrecord.Observation) { o.CapturedUnixNS += int64(time.Second) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f, s := setup(t, false)
			f.publish(t, "requester", mutate)
			if p, err := s.Get(context.Background(), "requester"); !errors.Is(err, ErrRefused) || p.RobotID != "" {
				t.Fatal("invalid source pose usable", err)
			}
		})
	}
}

func TestQueryRejectsReplayTamperingAndIdentityChange(t *testing.T) {
	for _, kind := range []string{"replay", "signature", "generation", "empty", "skew"} {
		t.Run(kind, func(t *testing.T) {
			f, s := setup(t, false)
			old := f.publish(t, "requester", nil)
			f.publish(t, "helper", nil)
			if _, err := s.QueryPair(context.Background(), "requester", "helper"); err != nil {
				t.Fatal(err)
			}
			source := f.cfg.Robots[0].Source
			want := ErrRefused
			switch kind {
			case "replay":
				f.records[source] = nil
				f.publish(t, "requester", func(o *spatialrecord.Observation) { o.PositionM[0] += 1 })
				if _, err := s.Get(context.Background(), "requester"); err != nil {
					t.Fatal(err)
				}
				f.records[source] = [][]byte{old}
			case "signature":
				var signed serviceorigin.SignedRecord
				json.Unmarshal(old, &signed)
				signed.Signature[0] ^= 1
				raw, _ := json.Marshal(signed)
				f.records[source] = [][]byte{raw}
			case "generation":
				f.generation++
			case "empty":
				f.records[source] = nil
				want = ErrUnavailable
			case "skew":
				f.records[source] = nil
				f.publish(t, "requester", func(o *spatialrecord.Observation) { o.SimulationNS -= int64(300 * time.Millisecond) })
				want = ErrUnavailable
			}
			if p, err := s.QueryPair(context.Background(), "requester", "helper"); !errors.Is(err, want) || p.Requester.RobotID != "" {
				t.Fatalf("invalid current pair %+v %v want %v", p, err, want)
			}
		})
	}
}

func TestConfigurationRequiresExactBindingAndKnownQueryID(t *testing.T) {
	f, s := setup(t, false)
	c := f.cfg
	c.Robots = append([]CommissionedRobot(nil), c.Robots...)
	c.Robots[0].Source.Device = ""
	if _, err := New(c, f); !errors.Is(err, ErrRefused) {
		t.Fatal("implicit local identity accepted")
	}
	if _, err := s.Query(context.Background(), []string{"unknown"}); !errors.Is(err, ErrRefused) {
		t.Fatal("unknown robot queried")
	}
	if _, err := s.QueryPair(context.Background(), "requester", "requester"); !errors.Is(err, ErrRefused) {
		t.Fatal("self-pair accepted")
	}
	if f.queries != 0 {
		t.Fatal("invalid query sent")
	}
}

func TestRelativeSamplesIncludeTimingUncertaintyAndZeroDistance(t *testing.T) {
	f, _ := setup(t, false)
	a := Position{RobotID: "requester", Observation: f.pose("requester"), TimingErrorBound: 30 * time.Millisecond}
	b := Position{RobotID: "helper", Observation: f.pose("helper"), TimingErrorBound: 30 * time.Millisecond}
	b.Observation.SimulationNS -= int64(200 * time.Millisecond)
	if _, err := relation(a, b, 250*time.Millisecond); !errors.Is(err, ErrUnavailable) {
		t.Fatal("combined timestamp uncertainty ignored")
	}
	b.Observation.SimulationNS = a.Observation.SimulationNS
	b.Observation.PositionM = append([]float64(nil), a.Observation.PositionM...)
	a.Observation.QuaternionWXYZ = []float64{math.Sqrt(.5), 0, 0, math.Sqrt(.5)}
	r, err := relation(a, b, 250*time.Millisecond)
	if err != nil || r.DistanceM != 0 || r.DistanceVarianceBoundM2 == nil || math.Abs(*r.DistanceVarianceBoundM2-.12) > 1e-12 || math.Abs(r.QuaternionWXYZ[3]+math.Sqrt(.5)) > 1e-12 {
		t.Fatalf("zero-separation uncertainty or orientation invalid: %+v %v", r, err)
	}
}
