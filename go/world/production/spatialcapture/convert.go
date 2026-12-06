// Package spatialcapture converts simulator sensor API responses into immutable
// spatial observations. It never reads scene/state truth or authorizes motion.
package spatialcapture

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/world"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

const (
	MaxSourceBytes = 1 << 20
	// The API omits ground height/tilt and target Z uncertainty. Their lifted
	// values must remain visibly conservative rather than silently precise.
	MinHeightVarianceM2 = .04
	MinTiltVarianceRad2 = .01
)

var (
	ErrSource       = errors.New("spatial capture source, acquisition clock or uncertainty refused")
	ErrScopeChanged = errors.New("spatial run, epoch, clock anchor or blueprint changed; recommission before continuing")
)

// SourceReady checks the immutable commissioned scope even on an unavailable
// batch. A reset/startup response may omit its scope until the first capture;
// a scope that is present must match. It never substitutes receipt timestamps.
func SourceReady(sensorJSON, blueprintJSON []byte, cfg Config) (bool, error) {
	if checkJSON(sensorJSON) != nil {
		return false, ErrSource
	}
	id, err := BlueprintID(blueprintJSON)
	if err != nil {
		return false, err
	}
	if id != cfg.Frame.Revision {
		return false, ErrScopeChanged
	}
	var header struct {
		Ready  *bool   `json:"ready"`
		Epoch  *uint64 `json:"epoch"`
		RunID  *string `json:"run_id"`
		Anchor *int64  `json:"simulation_anchor_unix_ns"`
		Error  *string `json:"error"`
	}
	if json.Unmarshal(sensorJSON, &header) != nil || header.Ready == nil {
		return false, ErrSource
	}
	if header.Epoch != nil && *header.Epoch != cfg.Epoch || header.RunID != nil && *header.RunID != cfg.RunID || header.Anchor != nil && *header.Anchor != cfg.SimulationAnchorUnixNS {
		return false, ErrScopeChanged
	}
	return *header.Ready && header.Error == nil, nil
}

// Config is explicit commissioning metadata, not inferred from simulator truth.
// The anchor stays fixed within an epoch; CapturedUnixNS always comes from the
// original camera acquisition stamp, never from HTTP receipt time. Height and
// tilt variances describe the information missing from the planar ground pose.
type Config struct {
	// PlanarRobots fixes which commissioned sources use planar LiDAR poses.
	// Omission preserves the air/ground fixture's inspector-only contract.
	PlanarRobots             []string       `json:"planar_robots,omitempty"`
	RunID                    string         `json:"run_id"`
	ScenarioVersion          string         `json:"scenario_version"`
	Epoch                    uint64         `json:"epoch"`
	SimulationAnchorUnixNS   int64          `json:"simulation_anchor_unix_ns"`
	Frame                    world.FrameRef `json:"frame"`
	Stream                   string         `json:"stream"`
	ClockErrorBound          time.Duration  `json:"clock_error_bound_ns"`
	GroundHeightM            float64        `json:"ground_height_m"`
	GroundHeightVarianceM2   float64        `json:"ground_height_variance_m2"`
	GroundTiltVarianceRad2   float64        `json:"ground_tilt_variance_rad2"`
	SightingHeightVarianceM2 float64        `json:"sighting_height_variance_m2"`
}

func (c Config) planar(robot string) bool {
	if c.PlanarRobots == nil {
		return robot == "inspector"
	}
	for _, id := range c.PlanarRobots {
		if id == robot {
			return true
		}
	}
	return false
}

func (c Config) validPlanarRobots() bool {
	if c.PlanarRobots == nil {
		return true
	}
	if len(c.PlanarRobots) < 1 || len(c.PlanarRobots) > 2 {
		return false
	}
	seen := map[string]bool{}
	for _, id := range c.PlanarRobots {
		if (id != "inspector" && id != "scout") || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// Evidence contains exactly the API response bytes named by Observation.Evidence.
// LineageRecordIDs are references found inside those bytes, not claims that the
// bytes are the corresponding Wendy Data frame, pose or LiDAR record itself.
type Capture struct {
	Observation      spatialrecord.Observation    `json:"observation"`
	Publication      serviceorigin.PublishRequest `json:"publication"`
	Evidence         map[string][]byte            `json:"-"`
	LineageRecordIDs []string                     `json:"lineage_record_ids,omitempty"`
}

type stamp struct {
	Epoch        uint64 `json:"epoch"`
	SimulationNS int64  `json:"simulation_ns"`
	HostUnixNS   int64  `json:"host_unix_ns"`
	CaptureID    string `json:"capture_id"`
}
type pose struct {
	Epoch           uint64      `json:"epoch"`
	SimulationNS    int64       `json:"simulation_ns"`
	Trusted         bool        `json:"trusted"`
	Valid           bool        `json:"valid"`
	Pose            []float64   `json:"pose"`
	Position        []float64   `json:"position"`
	Quaternion      []float64   `json:"quaternion_wxyz"`
	Covariance      [][]float64 `json:"covariance"`
	Confidence      float64     `json:"confidence"`
	BlueprintID     string      `json:"blueprint_id"`
	Method          string      `json:"method"`
	Source          string      `json:"source"`
	InputRecordID   string      `json:"input_record_id"`
	CovarianceOrder []string    `json:"covariance_order"`
}
type detection struct {
	Accepted     bool        `json:"accepted"`
	Stamp        stamp       `json:"stamp"`
	TargetXYZ    []float64   `json:"target_xyz"`
	CovarianceXY [][]float64 `json:"covariance_xy"`
	Quality      float64     `json:"quality_score"`
	Observation  struct {
		stamp
		FrameRecordID string `json:"frame_record_id"`
		PoseRecordID  string `json:"pose_record_id"`
		Sensor        string `json:"sensor"`
	} `json:"observation"`
}
type sensors struct {
	Ready        bool                 `json:"ready"`
	Epoch        uint64               `json:"epoch"`
	SimulationNS int64                `json:"simulation_ns"`
	Poses        map[string]pose      `json:"poses"`
	Observations map[string]detection `json:"observations"`
	Error        *string              `json:"error"`
	Stamp        *stamp               `json:"stamp"`
	RunID        string               `json:"run_id"`
	Anchor       int64                `json:"simulation_anchor_unix_ns"`
}

func digest(raw []byte) string { h := sha256.Sum256(raw); return hex.EncodeToString(h[:]) }
func finite(v float64) bool    { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func positive(v float64) bool  { return finite(v) && v > 0 && v <= 1e4 }
func bounded(s string, limit int) bool {
	return s != "" && len(s) <= limit && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\x00\r\n")
}

// checkJSON rejects duplicate fields, trailing values and unreasonable nesting.
// Silently choosing the last duplicate could detach a digest from its meaning.
func checkJSON(raw []byte) error {
	if len(raw) == 0 || len(raw) > MaxSourceBytes {
		return ErrSource
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var value func(int) error
	value = func(depth int) error {
		if depth > 24 {
			return ErrSource
		}
		t, err := d.Token()
		if err != nil {
			return ErrSource
		}
		if delim, ok := t.(json.Delim); ok {
			switch delim {
			case '{':
				seen := map[string]bool{}
				for d.More() {
					key, err := d.Token()
					if err != nil {
						return ErrSource
					}
					k, ok := key.(string)
					if !ok || seen[k] {
						return ErrSource
					}
					seen[k] = true
					if err := value(depth + 1); err != nil {
						return err
					}
				}
			case '[':
				for d.More() {
					if err := value(depth + 1); err != nil {
						return err
					}
				}
			default:
				return ErrSource
			}
			end, err := d.Token()
			if err != nil || delim == '{' && end != json.Delim('}') || delim == '[' && end != json.Delim(']') {
				return ErrSource
			}
		}
		return nil
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return ErrSource
	}
	return nil
}

// BlueprintID checks the provider's hash of its ordered, compact JSON before
// the final id member was added. A separate evidence digest names the complete
// HTTP response bytes, including whitespace and id. This matches the provider's
// actual Python compact_json contract without pretending it uses sorted keys.
func BlueprintID(raw []byte) (string, error) {
	if checkJSON(raw) != nil {
		return "", ErrSource
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	first, _ := d.Token()
	if first != json.Delim('{') {
		return "", ErrSource
	}
	var content bytes.Buffer
	content.WriteByte('{')
	var id, schema, frame string
	seen := map[string]bool{}
	for d.More() {
		t, _ := d.Token()
		key, ok := t.(string)
		if !ok {
			return "", ErrSource
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return "", ErrSource
		}
		seen[key] = true
		if key == "id" {
			if json.Unmarshal(v, &id) != nil {
				return "", ErrSource
			}
			continue
		}
		if key != "schema" && key != "frame" && key != "bounds" && key != "objects" {
			return "", ErrSource
		}
		if content.Len() > 1 {
			content.WriteByte(',')
		}
		k, _ := json.Marshal(key)
		content.Write(k)
		content.WriteByte(':')
		if json.Compact(&content, v) != nil {
			return "", ErrSource
		}
		if key == "schema" {
			_ = json.Unmarshal(v, &schema)
		}
		if key == "frame" {
			_ = json.Unmarshal(v, &frame)
		}
	}
	content.WriteByte('}')
	if len(seen) != 5 || schema != "wendy.courtyard.blueprint.v1" || frame != "courtyard ENU floor origin" || id != digest(content.Bytes()) {
		return "", ErrSource
	}
	return id, nil
}

func flatten(v [][]float64, n int) ([]float64, error) {
	if len(v) != n {
		return nil, ErrSource
	}
	out := make([]float64, 0, n*n)
	for _, row := range v {
		if len(row) != n {
			return nil, ErrSource
		}
		out = append(out, row...)
	}
	return out, nil
}

func required(raw json.RawMessage, keys ...string) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ErrSource
	}
	for _, key := range keys {
		if len(fields[key]) == 0 || bytes.Equal(fields[key], []byte("null")) {
			return ErrSource
		}
	}
	return nil
}

func requiredSourceFields(raw []byte) error {
	if required(raw, "ready", "epoch", "simulation_ns", "poses", "observations") != nil {
		return ErrSource
	}
	var top map[string]json.RawMessage
	_ = json.Unmarshal(raw, &top)
	// /api/state carries evaluation truth and is deliberately not this input.
	for key := range top {
		if key != "ready" && key != "epoch" && key != "simulation_ns" && key != "poses" && key != "observations" && key != "error" && key != "recording" && key != "stamp" && key != "run_id" && key != "simulation_anchor_unix_ns" {
			return ErrSource
		}
	}
	var poses, observations map[string]json.RawMessage
	if json.Unmarshal(top["poses"], &poses) != nil || json.Unmarshal(top["observations"], &observations) != nil {
		return ErrSource
	}
	for _, p := range poses {
		if required(p, "epoch", "simulation_ns") != nil {
			return ErrSource
		}
	}
	for _, d := range observations {
		var value map[string]json.RawMessage
		if json.Unmarshal(d, &value) != nil || required(value["stamp"], "epoch", "simulation_ns", "host_unix_ns", "capture_id") != nil {
			return ErrSource
		}
	}
	if v, ok := top["stamp"]; ok && required(v, "epoch", "simulation_ns", "host_unix_ns", "capture_id") != nil {
		return ErrSource
	}
	return nil
}

func source(sensorJSON, blueprintJSON []byte, cfg Config) (sensors, stamp, string, error) {
	var s sensors
	if !cfg.validPlanarRobots() {
		return s, stamp{}, "", ErrSource
	}
	if !bounded(cfg.RunID, 128) || !bounded(cfg.ScenarioVersion, 128) || !bounded(cfg.Stream, 128) || cfg.Epoch == 0 || cfg.SimulationAnchorUnixNS <= 0 || cfg.ClockErrorBound <= 0 || cfg.ClockErrorBound > 250*time.Millisecond || cfg.Frame.Validate() != nil || !finite(cfg.GroundHeightM) || cfg.GroundHeightM < 0 || cfg.GroundHeightM > 10 || !positive(cfg.GroundHeightVarianceM2) || cfg.GroundHeightVarianceM2 < MinHeightVarianceM2 || !positive(cfg.GroundTiltVarianceRad2) || cfg.GroundTiltVarianceRad2 < MinTiltVarianceRad2 || !positive(cfg.SightingHeightVarianceM2) || cfg.SightingHeightVarianceM2 < MinHeightVarianceM2 || checkJSON(sensorJSON) != nil || requiredSourceFields(sensorJSON) != nil || json.Unmarshal(sensorJSON, &s) != nil {
		return s, stamp{}, "", ErrSource
	}
	id, err := BlueprintID(blueprintJSON)
	if err != nil || cfg.Frame.Revision != id || !s.Ready || s.Error != nil || s.Epoch != cfg.Epoch || s.SimulationNS < 0 || s.SimulationNS > math.MaxInt64-cfg.SimulationAnchorUnixNS || len(s.Observations) == 0 {
		return s, stamp{}, "", ErrSource
	}
	// Each rendered camera carries the coherent snapshot's original host stamp.
	// No stamp is synthesized for poses whose source API omits host time.
	var acquired stamp
	for robot, d := range s.Observations {
		if robot != "scout" && robot != "inspector" {
			return s, stamp{}, "", ErrSource
		}
		t := d.Stamp
		if t.Epoch != s.Epoch || t.SimulationNS != s.SimulationNS || t.HostUnixNS <= 0 || !bounded(t.CaptureID, 128) {
			return s, stamp{}, "", ErrSource
		}
		if acquired.HostUnixNS != 0 && acquired != t {
			return s, stamp{}, "", ErrSource
		}
		acquired = t
		if d.Accepted && d.Observation.stamp != t {
			return s, stamp{}, "", ErrSource
		}
	}
	for robot, p := range s.Poses {
		if robot != "scout" && robot != "inspector" || p.Epoch != s.Epoch || p.SimulationNS != s.SimulationNS {
			return s, stamp{}, "", ErrSource
		}
	}
	if s.Stamp != nil && *s.Stamp != acquired || s.RunID != "" && s.RunID != cfg.RunID || s.Anchor != 0 && s.Anchor != cfg.SimulationAnchorUnixNS {
		return s, stamp{}, "", ErrSource
	}
	return s, acquired, id, nil
}

func makeCapture(o spatialrecord.Observation, cfg Config, sources [][]byte, lineage []string) (Capture, error) {
	c := Capture{Evidence: map[string][]byte{}}
	for _, raw := range sources {
		h := digest(raw)
		if _, ok := c.Evidence[h]; ok {
			continue
		}
		c.Evidence[h] = bytes.Clone(raw)
		o.Evidence = append(o.Evidence, spatialrecord.Evidence{RecordID: "source-json/" + h, SHA256: h, MediaType: "application/json", Size: int64(len(raw))})
	}
	seen := map[string]bool{}
	for _, id := range lineage {
		if id == "" {
			continue
		}
		if !bounded(id, 256) {
			return c, ErrSource
		}
		// A durable ID embeds its real recorder run. Volatile IDs are explicitly
		// not promoted into durable lineage. They remain in the source JSON.
		if strings.HasPrefix(id, "volatile/") {
			continue
		}
		if !strings.HasPrefix(id, cfg.RunID+"/") {
			return c, ErrSource
		}
		if !seen[id] {
			c.LineageRecordIDs = append(c.LineageRecordIDs, id)
			seen[id] = true
		}
	}
	sort.Strings(c.LineageRecordIDs)
	payload, err := spatialrecord.Encode(o)
	if err != nil {
		return c, err
	}
	p := serviceorigin.PublishRequest{Entity: o.RobotID + "/" + o.Kind, ComponentType: spatialrecord.ComponentType, Stream: cfg.Stream, Frame: o.Frame, Timing: world.Timing{SampleTime: o.SampleTime(), ClockDomain: spatialrecord.ClockDomain(o.RunID), ErrorKnown: true, ErrorBound: cfg.ClockErrorBound}, TTL: o.Lifetime(), Payload: payload,
		Provenance: world.Provenance{Origin: world.Inferred, AppVersion: spatialrecord.AppVersion, ModelID: o.Method, ModelVersion: "spatialcapture-v1"}}
	for _, e := range o.Evidence {
		p.Provenance.Inputs = append(p.Provenance.Inputs, world.Input{ID: e.RecordID, Origin: world.Simulated, Simulation: &world.SimulationContext{RunID: o.RunID, ScenarioVersion: cfg.ScenarioVersion, ClockDomain: p.Timing.ClockDomain}})
	}
	if _, _, err := spatialrecord.ValidatePublication(p); err != nil {
		return c, err
	}
	c.Observation = o
	c.Publication = p
	return c, nil
}

func base(cfg Config, t stamp, blueprint, robot, kind, method string, quality float64) spatialrecord.Observation {
	return spatialrecord.Observation{Version: spatialrecord.Version, Kind: kind, RobotID: robot, RunID: cfg.RunID, SimulationEpoch: t.Epoch, SimulationNS: t.SimulationNS, SimulationAnchorUnixNS: cfg.SimulationAnchorUnixNS, CapturedUnixNS: t.HostUnixNS, Frame: cfg.Frame, Axes: spatialrecord.Axes, BlueprintSHA256: blueprint, Method: method, ConfidenceMeaning: spatialrecord.ConfidenceMeaning, Quality: quality}
}

// Convert reads only /api/sensors and the separately supplied /api/map survey.
// Rejected detections and invalid poses never acquire a spatial publication.
// Historical data retains its expired capture time; the publisher must check
// physical freshness before upload/signing, and the receiving host checks again.
func Convert(sensorJSON, blueprintJSON []byte, cfg Config) ([]Capture, error) {
	s, t, id, err := source(sensorJSON, blueprintJSON, cfg)
	if err != nil {
		return nil, err
	}
	var out []Capture
	for _, robot := range []string{"inspector", "scout"} {
		p, ok := s.Poses[robot]
		if !ok {
			continue
		}
		var o spatialrecord.Observation
		if cfg.planar(robot) {
			if !p.Trusted {
				continue
			}
			if p.BlueprintID != id || len(p.Pose) != 3 {
				return nil, ErrSource
			}
			cov, err := flatten(p.Covariance, 3)
			if err != nil {
				return nil, err
			}
			o = base(cfg, t, id, robot, "pose", p.Method+"; planar lift with configured height/tilt uncertainty", p.Confidence)
			o.PositionM = []float64{p.Pose[0], p.Pose[1], cfg.GroundHeightM}
			o.QuaternionWXYZ = []float64{math.Cos(p.Pose[2] / 2), 0, 0, math.Sin(p.Pose[2] / 2)}
			o.Covariance = make([]float64, 36)
			axes := []int{0, 1, 5}
			for i, a := range axes {
				for j, b := range axes {
					o.Covariance[a*6+b] = cov[i*3+j]
				}
			}
			o.Covariance[2*6+2] = cfg.GroundHeightVarianceM2
			o.Covariance[3*6+3] = cfg.GroundTiltVarianceRad2
			o.Covariance[4*6+4] = cfg.GroundTiltVarianceRad2
		} else {
			if !p.Valid {
				continue
			}
			if strings.Join(p.CovarianceOrder, ",") != "x,y,z,rx,ry,rz" || p.Source != "simulated noisy GNSS and IMU" {
				return nil, ErrSource
			}
			// GNSS/IMU exposes covariance, not a scalar confidence. Zero means no
			// reported fit quality; it is deliberately not invented from sigma.
			o = base(cfg, t, id, robot, "pose", p.Source+"; scalar fit quality unavailable", 0)
			o.PositionM = append([]float64(nil), p.Position...)
			o.QuaternionWXYZ = append([]float64(nil), p.Quaternion...)
			o.Covariance, err = flatten(p.Covariance, 6)
			if err != nil {
				return nil, err
			}
		}
		c, err := makeCapture(o, cfg, [][]byte{sensorJSON, blueprintJSON}, []string{p.InputRecordID})
		if err != nil {
			return nil, fmt.Errorf("%s pose: %w", robot, err)
		}
		out = append(out, c)
	}
	for _, robot := range []string{"inspector", "scout"} {
		d, ok := s.Observations[robot]
		if !ok || !d.Accepted {
			continue
		}
		p, ok := s.Poses[robot]
		if !ok || cfg.planar(robot) && !p.Trusted || !cfg.planar(robot) && !p.Valid {
			return nil, ErrSource
		}
		cov, err := flatten(d.CovarianceXY, 2)
		if err != nil {
			return nil, err
		}
		o := base(cfg, t, id, robot, "sighting", d.Observation.Sensor+"; configured positive height uncertainty", d.Quality)
		o.PositionM = append([]float64(nil), d.TargetXYZ...)
		o.Covariance = []float64{cov[0], cov[1], 0, cov[2], cov[3], 0, 0, 0, cfg.SightingHeightVarianceM2}
		c, err := makeCapture(o, cfg, [][]byte{sensorJSON, blueprintJSON}, []string{d.Observation.FrameRecordID, d.Observation.PoseRecordID, p.InputRecordID})
		if err != nil {
			return nil, fmt.Errorf("%s sighting: %w", robot, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// ProposeRevision is an explicit proposal, never a side effect of Convert or a
// receiver map update. It verifies both provider map hashes and links their exact
// bytes with the original sensor response. A proposal grants no map authority.
func ProposeRevision(sensorJSON, previousBlueprintJSON, candidateBlueprintJSON []byte, cfg Config, robot string, quality float64) (Capture, error) {
	if _, err := Convert(sensorJSON, previousBlueprintJSON, cfg); err != nil {
		return Capture{}, err
	}
	s, t, parent, err := source(sensorJSON, previousBlueprintJSON, cfg)
	if err != nil {
		return Capture{}, err
	}
	p, ok := s.Poses[robot]
	if !ok || robot == "inspector" && !p.Trusted || robot == "scout" && !p.Valid {
		return Capture{}, ErrSource
	}
	next, err := BlueprintID(candidateBlueprintJSON)
	if err != nil || next == parent {
		return Capture{}, ErrSource
	}
	o := base(cfg, t, parent, robot, "map_revision", "explicit survey revision proposal linked to sensor capture", quality)
	o.MapRevision = &spatialrecord.Revision{ParentSHA256: parent, SHA256: next, Status: "proposed"}
	return makeCapture(o, cfg, [][]byte{sensorJSON, previousBlueprintJSON, candidateBlueprintJSON}, []string{p.InputRecordID})
}
