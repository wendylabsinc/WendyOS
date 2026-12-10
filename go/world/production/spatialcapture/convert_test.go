package spatialcapture

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

func blueprintFixture() []byte {
	raw := []byte(`{"schema":"wendy.courtyard.blueprint.v1","frame":"courtyard ENU floor origin","bounds":{"x":[-3.1,3.1],"y":[-2.25,2.25]},"objects":[{"center":[2.0,1.0],"half_size":[0.3,0.2]}]}`)
	return append(append(bytes.Clone(raw[:len(raw)-1]), []byte(`,"id":"`+digest(raw)+`"`)...), '}')
}

func TestTwoGroundSourcesRequireExplicitPlanarCommissioning(t *testing.T) {
	raw, bp, cfg := fixture(t)
	raw = mutate(t, raw, func(v map[string]any) {
		poses := object(t, v["poses"])
		poses["scout"] = poses["inspector"]
		object(t, object(t, v["observations"])["scout"])["accepted"] = false
	})
	captures, err := Convert(raw, bp, cfg)
	if err != nil || len(captures) != 1 {
		t.Fatal("uncommissioned planar scout published", err)
	}
	cfg.PlanarRobots = []string{"scout", "inspector"}
	captures, err = Convert(raw, bp, cfg)
	if err != nil || len(captures) != 2 || captures[1].Observation.RobotID != "scout" || captures[1].Observation.Covariance[14] != .04 {
		t.Fatal("two planar sources not conservatively lifted", err)
	}
	for _, ids := range [][]string{{}, {"unknown"}, {"scout", "scout"}} {
		cfg.PlanarRobots = ids
		if _, err := Convert(raw, bp, cfg); err == nil {
			t.Fatal("invalid commissioning accepted", ids)
		}
	}
}
func fixture(t *testing.T) ([]byte, []byte, Config) {
	t.Helper()
	blueprint := blueprintFixture()
	id, err := BlueprintID(blueprint)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{RunID: "recording-run", ScenarioVersion: "sensor-demo-v1", Epoch: 2, SimulationAnchorUnixNS: 1700000000000000000, Frame: world.FrameRef{ID: "courtyard", Revision: id}, Stream: "spatial", ClockErrorBound: time.Millisecond, GroundHeightM: .3, GroundHeightVarianceM2: .04, GroundTiltVarianceRad2: .01, SightingHeightVarianceM2: .04}
	s := map[string]any{"ready": true, "epoch": 2, "simulation_ns": int64(1000000000), "error": nil, "recording": "Wendy Data durable local journal"}
	s["poses"] = map[string]any{
		"inspector": map[string]any{"epoch": 2, "simulation_ns": int64(1000000000), "trusted": true, "pose": []float64{1.2, -.4, .7}, "covariance": [][]float64{{.01, .001, .0002}, {.001, .02, .0003}, {.0002, .0003, .003}}, "confidence": .8, "method": "measured planar LiDAR matched to static blueprint", "blueprint_id": id, "input_record_id": "recording-run/42"},
		"scout":     map[string]any{"epoch": 2, "simulation_ns": int64(1000000000), "valid": true, "position": []float64{-1, 2, 1.3}, "quaternion_wxyz": []float64{1, 0, 0, 0}, "covariance": [][]float64{{.01, 0, 0, 0, 0, 0}, {0, .01, 0, 0, 0, 0}, {0, 0, .02, 0, 0, 0}, {0, 0, 0, .003, 0, 0}, {0, 0, 0, 0, .003, 0}, {0, 0, 0, 0, 0, .003}}, "covariance_order": []string{"x", "y", "z", "rx", "ry", "rz"}, "source": "simulated noisy GNSS and IMU"},
	}
	stamp := map[string]any{"epoch": 2, "simulation_ns": int64(1000000000), "host_unix_ns": int64(1700000002000000000), "capture_id": "2/8"}
	observation := map[string]any{"epoch": 2, "simulation_ns": int64(1000000000), "host_unix_ns": int64(1700000002000000000), "capture_id": "2/8", "frame_record_id": "recording-run/44", "pose_record_id": "recording-run/43", "sensor": "rendered RGB-D red-border/white-square detector with estimated camera pose"}
	s["observations"] = map[string]any{"inspector": map[string]any{"accepted": false, "reason": "no_marker", "stamp": stamp}, "scout": map[string]any{"accepted": true, "stamp": stamp, "target_xyz": []float64{2, .8, .25}, "covariance_xy": [][]float64{{.02, .001}, {.001, .03}}, "quality_score": .9, "observation": observation}}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return raw, blueprint, cfg
}

func mutate(t *testing.T, raw []byte, f func(map[string]any)) []byte {
	t.Helper()
	var v map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&v) != nil {
		t.Fatal("fixture")
	}
	f(v)
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func object(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatal("fixture object")
	}
	return m
}

func TestConvertActualAPIShapePreservesClockCovarianceAndJSONEvidence(t *testing.T) {
	raw, bp, cfg := fixture(t)
	captures, err := Convert(raw, bp, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(captures) != 3 {
		t.Fatalf("got %d", len(captures))
	}
	for _, c := range captures {
		o := c.Observation
		decoded, deadline, err := spatialrecord.ValidatePublication(c.Publication)
		if err != nil || decoded.RobotID != o.RobotID || o.SimulationNS != 1000000000 || o.CapturedUnixNS != 1700000002000000000 || o.SampleTime().UnixNano() != 1700000001000000000 {
			t.Fatal("acquisition clock changed", err)
		}
		if deadline.UnixNano() != o.CapturedUnixNS+int64(5*time.Second-time.Millisecond) || c.Publication.Entity != o.RobotID+"/"+o.Kind {
			t.Fatal("expiry or identity changed")
		}
		for _, e := range o.Evidence {
			if e.MediaType != "application/json" || e.RecordID != "source-json/"+e.SHA256 || e.SHA256 != digest(c.Evidence[e.SHA256]) || e.Size != int64(len(c.Evidence[e.SHA256])) {
				t.Fatal("false evidence claim")
			}
		}
		if !bytes.Equal(c.Evidence[digest(raw)], raw) || !bytes.Equal(c.Evidence[digest(bp)], bp) {
			t.Fatal("source bytes changed")
		}
	}
	ground := captures[0].Observation
	if ground.PositionM[2] != .3 || math.Abs(ground.QuaternionWXYZ[3]-math.Sin(.35)) > 1e-12 || ground.Covariance[5] != .0002 || ground.Covariance[5*6+1] != .0003 || ground.Covariance[2*6+2] != .04 || ground.Covariance[3*6+3] != .01 {
		t.Fatal("planar covariance lift wrong")
	}
	if captures[1].Observation.Quality != 0 {
		t.Fatal("invented GNSS fit quality")
	}
	sighting := captures[2]
	if sighting.Observation.Kind != "sighting" || sighting.Observation.Covariance[1] != .001 || sighting.Observation.Covariance[8] != .04 || strings.Join(sighting.LineageRecordIDs, ",") != "recording-run/43,recording-run/44" {
		t.Fatal("sighting uncertainty or lineage changed")
	}
}

func TestConvertRefusesMissingAndIncoherentAcquisitionOrTruthInputs(t *testing.T) {
	raw, bp, cfg := fixture(t)
	for name, change := range map[string]func(map[string]any){
		"unready":            func(v map[string]any) { v["ready"] = false },
		"truth endpoint":     func(v map[string]any) { v["robots"] = map[string]any{"truth": true} },
		"missing simulation": func(v map[string]any) { delete(v, "simulation_ns") },
		"missing original time": func(v map[string]any) {
			d := object(t, object(t, v["observations"])["scout"])
			delete(object(t, d["stamp"]), "host_unix_ns")
		},
		"different acquisition": func(v map[string]any) {
			d := object(t, object(t, v["observations"])["scout"])
			object(t, d["stamp"])["host_unix_ns"] = int64(1700000002000000001)
		},
		"different epoch": func(v map[string]any) { p := object(t, object(t, v["poses"])["inspector"]); p["epoch"] = 3 },
		"wrong blueprint": func(v map[string]any) {
			p := object(t, object(t, v["poses"])["inspector"])
			p["blueprint_id"] = strings.Repeat("a", 64)
		},
		"wrong run lineage": func(v map[string]any) {
			p := object(t, object(t, v["poses"])["inspector"])
			p["input_record_id"] = "other-run/42"
		},
		"singular covariance": func(v map[string]any) {
			p := object(t, object(t, v["poses"])["inspector"])
			p["covariance"] = [][]float64{{0, 0, 0}, {0, 0, 0}, {0, 0, 0}}
		},
		"wrong coordinate order": func(v map[string]any) {
			p := object(t, object(t, v["poses"])["scout"])
			p["covariance_order"] = []string{"x", "y", "z", "rz", "ry", "rx"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Convert(mutate(t, raw, change), bp, cfg); err == nil {
				t.Fatal("accepted invalid source")
			}
		})
	}
	if _, err := Convert(bytes.Replace(raw, []byte(`"ready":true`), []byte(`"ready":false,"ready":true`), 1), bp, cfg); err == nil {
		t.Fatal("duplicate source key accepted")
	}
	cfg.GroundHeightVarianceM2 = .00001
	if _, err := Convert(raw, bp, cfg); err == nil {
		t.Fatal("invented precise missing height")
	}
}

func TestBlueprintHashAndExplicitRevision(t *testing.T) {
	raw, bp, cfg := fixture(t)
	bad := bytes.Replace(bp, []byte("2.0"), []byte("3.0"), 1)
	if _, err := BlueprintID(bad); err == nil {
		t.Fatal("tampered survey accepted")
	}
	if _, err := ProposeRevision(raw, bp, bp, cfg, "inspector", .6); err == nil {
		t.Fatal("unchanged survey proposed")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(bp, &fields) != nil {
		t.Fatal("fixture")
	}
	delete(fields, "id")
	fields["objects"] = json.RawMessage(`[{"center":[2.1,1.0],"half_size":[0.3,0.2]}]`)
	content, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	candidate := append(append(bytes.Clone(content[:len(content)-1]), []byte(`,"id":"`+digest(content)+`"`)...), '}')
	c, err := ProposeRevision(raw, bp, candidate, cfg, "inspector", .6)
	if err != nil {
		t.Fatal(err)
	}
	if c.Observation.MapRevision.Status != "proposed" || c.Observation.MapRevision.ParentSHA256 != cfg.Frame.Revision || len(c.Evidence) != 3 || c.Publication.TTL != 60*time.Second {
		t.Fatal("proposal authority/evidence changed")
	}
}

func TestRejectedCameraStillSuppliesOriginalCaptureClock(t *testing.T) {
	raw, bp, cfg := fixture(t)
	raw = mutate(t, raw, func(v map[string]any) {
		d := object(t, object(t, v["observations"])["scout"])
		d["accepted"] = false
		delete(d, "observation")
	})
	c, err := Convert(raw, bp, cfg)
	if err != nil || len(c) != 2 {
		t.Fatal("rejected camera stamp was lost", err)
	}
}
