package agentmodule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

// Direct schema fixtures start after signature verification; they make no
// socket/enrollment claim. The final test uses real signed journals and the
// existing direct replica transport fixture, independently of native mesh TLS.
func spatialSchemaFixture(t *testing.T, kind string) (*Manager, *moduleClock, spatialrecord.Observation, serviceorigin.VerifiedRecord) {
	t.Helper()
	policy := basePolicy()
	policy.ExecutionDomain = "simulation"
	policy.SampleClockDomain = spatialrecord.ClockDomain("schema-run")
	clock := moduleTestClock()
	m := &Manager{cfg: Config{Policy: policy}, deps: Dependencies{Clock: clock,
		SampleNow:     func() time.Time { return moduleTestNow.Add(100 * time.Millisecond) },
		PolicyCurrent: func(context.Context) error { return nil }}}
	o := spatialrecord.Observation{Version: spatialrecord.Version, Kind: kind, RobotID: "scout", RunID: "schema-run",
		SimulationEpoch: 4, SimulationNS: int64(time.Second), SimulationAnchorUnixNS: moduleTestNow.Add(-time.Second).UnixNano(),
		CapturedUnixNS: moduleTestNow.UnixNano(), Frame: policy.Frames[0], Axes: spatialrecord.Axes,
		BlueprintSHA256: strings.Repeat("a", 64), Method: "measured-lidar-rgbd", ConfidenceMeaning: spatialrecord.ConfidenceMeaning,
		Quality: .7, PositionM: []float64{1, 2, .5}, QuaternionWXYZ: []float64{1, 0, 0, 0}, Covariance: make([]float64, 36),
		Evidence: []spatialrecord.Evidence{{RecordID: "schema-run/camera/24", SHA256: strings.Repeat("b", 64), MediaType: "image/png", Size: 512}}}
	for i := 0; i < 6; i++ {
		o.Covariance[i*6+i] = .01
	}
	switch kind {
	case "sighting":
		o.QuaternionWXYZ = nil
		o.Covariance = []float64{.01, 0, 0, 0, .01, 0, 0, 0, .01}
	case "map_revision":
		o.PositionM, o.QuaternionWXYZ, o.Covariance = nil, nil, nil
		o.MapRevision = &spatialrecord.Revision{ParentSHA256: o.BlueprintSHA256, SHA256: strings.Repeat("c", 64), Status: "proposed"}
	}
	raw, err := spatialrecord.Encode(o)
	if err != nil {
		t.Fatal(err)
	}
	p := serviceorigin.PublishRequest{Entity: o.RobotID + "/" + kind, ComponentType: spatialrecord.ComponentType, Stream: "spatial",
		Frame: o.Frame, Timing: world.Timing{SampleTime: moduleTestNow, ClockDomain: policy.SampleClockDomain, ErrorKnown: true, ErrorBound: 5 * time.Millisecond},
		TTL: 2 * time.Second, Payload: raw, Provenance: world.Provenance{Origin: world.Inferred, AppVersion: spatialrecord.AppVersion,
			ModelID: o.Method, ModelVersion: "test-v1", Inputs: []world.Input{{ID: o.Evidence[0].RecordID, Origin: world.Simulated,
				Simulation: &world.SimulationContext{RunID: o.RunID, ScenarioVersion: "test-v1", ClockDomain: policy.SampleClockDomain}}}}}
	v := serviceorigin.VerifiedRecord{Record: serviceorigin.Record{Version: serviceorigin.Version, AuthorityDomain: serviceorigin.AuthorityDomain,
		Epoch: 3, Sequence: 7, IssuedAtUnixMS: moduleTestNow.UnixMilli(), ExpiresAtUnixMS: moduleTestNow.Add(time.Minute).UnixMilli(),
		Scope: serviceorigin.Scope{Tenant: policy.Tenant, Site: policy.Site, Device: policy.Device, App: "com.example.spatial", Service: "observations",
			DeploymentGeneration: 1, ExecutionDomain: "simulation", Publish: []serviceorigin.PublishScope{{ComponentType: p.ComponentType, Stream: p.Stream}}}, Publication: p}}
	return m, clock, o, v
}

func spatialSchemaPayload(t *testing.T, v *serviceorigin.VerifiedRecord, o spatialrecord.Observation) {
	t.Helper()
	// Bypass Encode deliberately: malformed payloads must reach the admission
	// validator rather than fail inside the fixture constructor.
	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	v.Record.Publication.Payload = raw
}

func TestSpatialSchemaClosedVocabularyAndBindings(t *testing.T) {
	for _, kind := range []string{"pose", "sighting", "map_revision"} {
		t.Run(kind, func(t *testing.T) {
			m, _, _, v := spatialSchemaFixture(t, kind)
			if err := m.admitSchema(context.Background(), v); err != nil {
				t.Fatal("valid source-attested observation refused", err)
			}
		})
	}
	mutations := map[string]func(*Manager, *spatialrecord.Observation, *serviceorigin.PublishRequest){
		"uncommissioned frame": func(_ *Manager, o *spatialrecord.Observation, p *serviceorigin.PublishRequest) {
			o.Frame.Revision = "another-survey"
			p.Frame = o.Frame
		},
		"wrong run": func(_ *Manager, o *spatialrecord.Observation, _ *serviceorigin.PublishRequest) { o.RunID = "old-run" },
		"another robot entity": func(_ *Manager, _ *spatialrecord.Observation, p *serviceorigin.PublishRequest) {
			p.Entity = "inspector/pose"
		},
		"wrong sample clock": func(_ *Manager, _ *spatialrecord.Observation, p *serviceorigin.PublishRequest) {
			p.Timing.ClockDomain = "utc"
		},
		"retimed sample": func(_ *Manager, _ *spatialrecord.Observation, p *serviceorigin.PublishRequest) {
			p.Timing.SampleTime = p.Timing.SampleTime.Add(time.Nanosecond)
		},
		"unknown clock error": func(_ *Manager, _ *spatialrecord.Observation, p *serviceorigin.PublishRequest) {
			p.Timing.ErrorKnown = false
		},
		"mismatched lineage": func(_ *Manager, _ *spatialrecord.Observation, p *serviceorigin.PublishRequest) {
			p.Provenance.Inputs[0].ID = "unrelated-capture"
		},
		"unknown covariance": func(_ *Manager, o *spatialrecord.Observation, _ *serviceorigin.PublishRequest) { o.Covariance = nil },
		"indefinite covariance": func(_ *Manager, o *spatialrecord.Observation, _ *serviceorigin.PublishRequest) {
			o.Covariance[1], o.Covariance[6] = .5, .5
		},
		"physical policy": func(m *Manager, _ *spatialrecord.Observation, _ *serviceorigin.PublishRequest) {
			m.cfg.Policy.ExecutionDomain = "physical"
		},
		"motion payload kind": func(_ *Manager, o *spatialrecord.Observation, _ *serviceorigin.PublishRequest) { o.Kind = "goto" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			m, _, o, v := spatialSchemaFixture(t, "pose")
			mutate(m, &o, &v.Record.Publication)
			spatialSchemaPayload(t, &v, o)
			if m.admitSchema(context.Background(), v) == nil {
				t.Fatal("invalid spatial record admitted")
			}
		})
	}
	for _, remote := range []bool{false, true} {
		m, _, _, v := spatialSchemaFixture(t, "pose")
		m.cfg.Policy.ExecutionDomain, v.Record.Scope.ExecutionDomain = "physical", "physical"
		v.Record.Publication.Tombstone, v.Record.Publication.Payload = true, nil
		admit := m.admitSchema
		if remote {
			v.Record.Scope.Device += "-remote"
			admit = m.admitReplicaSchema
		}
		if admit(context.Background(), v) == nil {
			t.Fatal("physical spatial tombstone bypassed domain gate")
		}
	}
}

func TestSpatialSchemaOriginalPhysicalTimeAndExpiredRepair(t *testing.T) {
	for _, kind := range []string{"pose", "sighting", "map_revision"} {
		t.Run(kind, func(t *testing.T) {
			m, clock, o, v := spatialSchemaFixture(t, kind)
			// A caller's shorter two-second TTL caps map proposals too; the
			// schema's longer maximum is not a new receiver-time lease.
			clock.mu.Lock()
			clock.window.Earliest = moduleTestNow.Add(2 * time.Second)
			clock.window.Latest = clock.window.Earliest.Add(time.Millisecond)
			clock.window.Monotonic += 2 * time.Second
			clock.mu.Unlock()
			if m.admitSchema(context.Background(), v) == nil {
				t.Fatal("paused sample clock refreshed the original physical capture")
			}
			v.Record.Scope.Device += "-remote"
			if err := m.admitReplicaSchema(context.Background(), v); err != nil {
				t.Fatal("expired original must remain eligible for non-live high-water repair", err)
			}
			o.CapturedUnixNS = moduleTestNow.Add(time.Hour).UnixNano()
			spatialSchemaPayload(t, &v, o)
			if m.admitReplicaSchema(context.Background(), v) == nil {
				t.Fatal("remote future physical capture admitted with a current sample clock")
			}
			v.Record.Scope.Device = m.cfg.Policy.Device
			if m.admitSchema(context.Background(), v) == nil {
				t.Fatal("local future capture admitted")
			}
			clock.mu.Lock()
			clock.err = errors.New("authenticated physical clock unavailable")
			clock.mu.Unlock()
			o.CapturedUnixNS = moduleTestNow.UnixNano()
			spatialSchemaPayload(t, &v, o)
			if m.admitSchema(context.Background(), v) == nil {
				t.Fatal("physical clock failure admitted spatial estimate")
			}
		})
	}
}

func TestSpatialSchemaSignedReplicaExpiresWhileSampleClockPaused(t *testing.T) {
	a, b := newReplicaPairConfigured(t, func(_ int, cfg *Config) {
		cfg.Policy.ExecutionDomain = "simulation"
		cfg.Policy.SampleClockDomain = spatialrecord.ClockDomain("schema-run")
		for i := range cfg.Policy.Grants {
			for j := range cfg.Policy.Grants[i].Publish {
				cfg.Policy.Grants[i].Publish[j] = serviceorigin.PublishScope{ComponentType: spatialrecord.ComponentType, Stream: "spatial"}
			}
			for j := range cfg.Policy.Grants[i].Subscribe {
				cfg.Policy.Grants[i].Subscribe[j].ComponentType = spatialrecord.ComponentType
				cfg.Policy.Grants[i].Subscribe[j].Stream = "spatial"
			}
		}
		peer := &cfg.Replication.Peers[0]
		peer.Import[0].Component, peer.Import[0].Stream = spatialrecord.ComponentType, "spatial"
		peer.Export[0].Component, peer.Export[0].Stream = spatialrecord.ComponentType, "spatial"
	})
	startReplicaPair(t, a, b)
	writer := a.publisher(t, 0, 1)
	b.publisher(t, 1, 1)
	_, _, _, fixture := spatialSchemaFixture(t, "pose")
	wrong := fixture.Record.Publication
	wrong.Stream = "uncommissioned-spatial"
	if _, err := writer.Publish(context.Background(), wrong); err == nil {
		t.Fatal("spatial schema broadened the exact commissioned stream grant")
	}
	original := a.publish(t, writer, fixture.Record.Publication)
	local, err := a.m.filterCurrent(context.Background(), []serviceorigin.SignedRecord{original})
	if err != nil || len(local) != 1 {
		t.Fatal("current local spatial estimate unavailable", len(local), err)
	}
	b.sync(t)
	live := b.live(t)
	if len(live) != 1 || !bytes.Equal(live[0].Record, original.Record) || !bytes.Equal(live[0].Signature, original.Signature) {
		t.Fatal("signed spatial original was lost or rewritten")
	}
	reader := b.config.Policy.scope(b.config.Policy.Grants[1], 1)
	got, err := b.m.filterQueryCurrent(context.Background(), []serviceorigin.SignedRecord{original}, reader)
	if err != nil || len(got) != 1 {
		t.Fatal("current remote spatial estimate unavailable", len(got), err)
	}
	// Advance only the authenticated physical clock. The simulation remains
	// paused before its sample deadline throughout snapshot and final delivery.
	b.clock.mu.Lock()
	b.clock.window.Earliest = moduleTestNow.Add(2 * time.Second)
	b.clock.window.Latest = b.clock.window.Earliest.Add(time.Millisecond)
	b.clock.window.Monotonic += 2 * time.Second
	b.clock.mu.Unlock()
	if len(b.live(t)) != 0 {
		t.Fatal("remote snapshot refreshed expired spatial capture")
	}
	got, err = b.m.filterQueryCurrent(context.Background(), []serviceorigin.SignedRecord{original}, reader)
	if err == nil && len(got) != 0 {
		t.Fatal("final reader boundary refreshed expired spatial capture")
	}
	a.clock.mu.Lock()
	a.clock.window.Earliest = moduleTestNow.Add(2 * time.Second)
	a.clock.window.Latest = a.clock.window.Earliest.Add(time.Millisecond)
	a.clock.window.Monotonic += 2 * time.Second
	a.clock.mu.Unlock()
	local, err = a.m.filterCurrent(context.Background(), []serviceorigin.SignedRecord{original})
	if err == nil && len(local) != 0 {
		t.Fatal("local final read refreshed expired spatial capture")
	}
}
