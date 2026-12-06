package spatialrecord

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/trustedtime"
)

func valid(t *testing.T) (Observation, serviceorigin.PublishRequest) {
	t.Helper()
	stamp := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	o := Observation{Version: 1, Kind: "pose", RobotID: "scout", RunID: "trial", SimulationEpoch: 2, SimulationNS: 1_000_000_000, SimulationAnchorUnixNS: stamp.Add(-time.Second).UnixNano(), CapturedUnixNS: stamp.UnixNano(), Frame: world.FrameRef{ID: "courtyard-enu", Revision: "survey-1"}, Axes: Axes, BlueprintSHA256: strings.Repeat("a", 64), Method: "GNSS-IMU", ConfidenceMeaning: ConfidenceMeaning, Quality: .8, PositionM: []float64{1, 2, 1.8}, QuaternionWXYZ: []float64{1, 0, 0, 0}, Covariance: make([]float64, 36), Evidence: []Evidence{{RecordID: "run/42", SHA256: strings.Repeat("b", 64), MediaType: "application/json", Size: 200}}}
	for i := 0; i < 6; i++ {
		o.Covariance[i*6+i] = .01
	}
	raw, e := Encode(o)
	if e != nil {
		t.Fatal(e)
	}
	p := serviceorigin.PublishRequest{Entity: "scout/pose", ComponentType: ComponentType, Stream: "pose", Frame: o.Frame, Timing: world.Timing{SampleTime: stamp, ClockDomain: ClockDomain(o.RunID), ErrorKnown: true, ErrorBound: time.Millisecond}, TTL: 2 * time.Second, Payload: raw, Provenance: world.Provenance{Origin: world.Inferred, AppVersion: AppVersion, ModelID: o.Method, ModelVersion: "1", Inputs: []world.Input{{ID: "run/42", Origin: world.Simulated, Simulation: &world.SimulationContext{RunID: "trial", ScenarioVersion: "1", ClockDomain: ClockDomain("trial")}}}}}
	return o, p
}

func TestOriginalCaptureCapAndStrictSchema(t *testing.T) {
	o, p := valid(t)
	got, until, e := ValidatePublication(p)
	if e != nil || got.RobotID != o.RobotID || !until.Equal(time.Unix(0, o.CapturedUnixNS).Add(1999*time.Millisecond)) {
		t.Fatal(got, until, e)
	}
	var body map[string]any
	_ = json.Unmarshal(p.Payload, &body)
	body["motion_authority"] = true
	raw, _ := json.Marshal(body)
	if _, e = Decode(raw); e == nil {
		t.Fatal("unknown command-authority field accepted")
	}
	for _, mutate := range []func(*serviceorigin.PublishRequest){
		func(p *serviceorigin.PublishRequest) { p.Timing.SampleTime = p.Timing.SampleTime.Add(time.Nanosecond) },
		func(p *serviceorigin.PublishRequest) { p.Timing.ClockDomain = "simulation:another-run" },
		func(p *serviceorigin.PublishRequest) { p.Timing.ErrorKnown = false },
		func(p *serviceorigin.PublishRequest) { p.TTL = 6 * time.Second },
		func(p *serviceorigin.PublishRequest) { p.Frame.Revision = "other" },
		func(p *serviceorigin.PublishRequest) { p.Provenance.Inputs[0].ID = "different-input" },
	} {
		_, q := valid(t)
		mutate(&q)
		if _, _, e = ValidatePublication(q); e == nil {
			t.Fatal("altered frame/clock/lineage admitted")
		}
	}
}

func TestUnknownOrIndefiniteUncertaintyRejected(t *testing.T) {
	for _, change := range []func(*Observation){
		func(o *Observation) { o.Covariance = nil },
		func(o *Observation) { o.Covariance = make([]float64, 36) },
		func(o *Observation) { o.Covariance[1] = .9; o.Covariance[6] = .9 },
		func(o *Observation) { o.Covariance[1] = .001 },
		func(o *Observation) { o.QuaternionWXYZ[0] = 2 },
		func(o *Observation) { o.ConfidenceMeaning = "probability" },
		func(o *Observation) { o.Axes = "Y-up" },
		func(o *Observation) { o.Evidence[0].SHA256 = "unverified" },
	} {
		o, _ := valid(t)
		change(&o)
		if o.Validate() == nil {
			t.Fatal("malformed estimate accepted")
		}
	}
}

func TestMapChangeRemainsProposalAndParentBound(t *testing.T) {
	o, _ := valid(t)
	o.Kind = "map_revision"
	o.PositionM = nil
	o.QuaternionWXYZ = nil
	o.Covariance = nil
	o.MapRevision = &Revision{ParentSHA256: o.BlueprintSHA256, SHA256: strings.Repeat("c", 64), Status: "proposed"}
	if o.Validate() != nil {
		t.Fatal(o.Validate())
	}
	o.MapRevision.Status = "accepted"
	if o.Validate() == nil {
		t.Fatal("gossip could mark map accepted")
	}
	o.MapRevision.Status = "proposed"
	o.MapRevision.ParentSHA256 = strings.Repeat("d", 64)
	if o.Validate() == nil {
		t.Fatal("unbound map parent")
	}
}

func TestReceiverClockCannotRefreshOriginalAcquisition(t *testing.T) {
	o, _ := valid(t)
	capture := time.Unix(0, o.CapturedUnixNS)
	interval := trustedtime.Interval{Earliest: capture.Add(time.Second), Latest: capture.Add(time.Second + time.Millisecond), BootID: "test", Domain: "physical", Authenticated: true, Monotonic: time.Second, Source: "test"}
	if e := PhysicalCurrent(o, interval); e != nil {
		t.Fatal(e)
	}
	interval.Earliest = capture.Add(5 * time.Second)
	interval.Latest = interval.Earliest.Add(time.Millisecond)
	if PhysicalCurrent(o, interval) == nil {
		t.Fatal("expired retransmitted capture became live")
	}
	interval.Earliest = capture.Add(-time.Second)
	interval.Latest = interval.Earliest.Add(time.Millisecond)
	if PhysicalCurrent(o, interval) == nil {
		t.Fatal("future capture accepted")
	}
}
