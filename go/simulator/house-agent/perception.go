package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/perception"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
)

const houseAppID = "dev.wendy.house"

type houseRecorder struct {
	manager *data.Manager
	sockets string
}

func (r houseRecorder) record(stream, id string, value any) (perception.RecordingReceipt, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return perception.RecordingReceipt{}, err
	}
	sum := sha256.Sum256(raw)
	if id == "" {
		id = hex.EncodeToString(sum[:])
	}
	retention := int64(86400)
	duplicate, err := r.manager.RecordStream(houseAppID, "", stream, appconfig.RecordingStream{Mode: "durable", MediaType: "application/json",
		Storage: &appconfig.RecordingStorage{MaxBytes: 32 << 20, RetentionSeconds: &retention}}, &pb.Record{Id: id, Payload: raw})
	state := "COMMITTED"
	if duplicate {
		state = "DUPLICATE"
	}
	return perception.RecordingReceipt{RecordID: id, State: state}, err
}
func (r houseRecorder) Record(ctx context.Context, o perception.Observation) (perception.RecordingReceipt, error) {
	if r.sockets != "" {
		stream := "observations"
		if o.Source == "house-camera-model" {
			stream = "camera_estimates"
		}
		return (perception.WendyRecorder{Socket: filepath.Join(r.sockets, stream+".sock")}).Record(ctx, o)
	}
	return r.record("observations", "", o)
}
func (r houseRecorder) RecordTimeline(ctx context.Context, e perception.TimelineEntry) (perception.RecordingReceipt, error) {
	if r.sockets != "" {
		return (perception.WendyRecorder{Socket: filepath.Join(r.sockets, "timeline.sock")}).RecordTimeline(ctx, e)
	}
	return r.record("timeline", fmt.Sprintf("%s-r%d", e.ID, e.Revision), e)
}
func (h *house) openPerception() error {
	store, err := perception.Open(filepath.Join(h.cfg.directory, "perception.db"), perception.DefaultLimits())
	if err != nil {
		return err
	}
	store.SetClock(time.Now)
	h.perception = store
	h.recorder.sockets = os.Getenv("WENDY_DATA_STREAM_DIR")
	if h.recorder.sockets == "" {
		h.recorder.manager, err = data.NewManager(filepath.Join(h.cfg.directory, "recordings"))
		if err != nil {
			_ = store.Close()
			h.perception = nil
			return err
		}
	}
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-h.ctx.Done():
				return
			case <-ticker.C:
			}
			if err := h.capture(h.ctx); err != nil {
				h.mu.Lock()
				h.recordingError = err.Error()
				h.mu.Unlock()
			}
		}
	}()
	return nil
}
func (h *house) capture(ctx context.Context) error {
	var state struct {
		RunID      string                    `json:"run_id"`
		Captured   float64                   `json:"captured_at"`
		Time       float64                   `json:"simulation_seconds"`
		Sensors    map[string]float64        `json:"sensors"`
		Appliances map[string]map[string]any `json:"appliances"`
		Cup        struct {
			Location string `json:"location"`
		} `json:"cup"`
		Dirt   map[string]float64 `json:"dirt"`
		Vision struct {
			Cameras []cameraEstimate `json:"cameras"`
		} `json:"vision"`
	}
	if err := h.call(ctx, "GET", "/state", nil, &state); err != nil {
		return err
	}
	if state.Captured <= 0 || state.RunID == "" {
		return fmt.Errorf("simulator omitted acquisition identity")
	}
	stamp := time.Unix(0, int64(state.Captured*1e9)).UTC()
	sequence := uint64(state.Time*1000) + 1
	observations := []perception.Observation{}
	add := func(entity, property, unit string, value perception.Value) {
		observations = append(observations, perception.Observation{
			Version: 1, ID: fmt.Sprintf("%s-%s-%s-%d", state.RunID, entity, property, sequence), Channel: perception.Channel{Source: "house-simulation", Entity: entity, Property: property, Origin: "simulated"},
			Value: value, Unit: unit, At: stamp, ClockDomain: "HOUSE_SIMULATOR_HOST", Epoch: state.RunID, Sequence: sequence, ValidForMS: 3000, Quality: "good"})
	}
	for name, value := range state.Sensors {
		unit := "W"
		if name == "living_room_temperature_c" {
			unit = "Cel"
		}
		add("house", name, unit, perception.Number(value))
	}
	for name, settings := range state.Appliances {
		for property, value := range settings {
			switch v := value.(type) {
			case bool:
				add(name, property, "", perception.Boolean(v))
			case float64:
				unit := ""
				if property == "target_c" {
					unit = "Cel"
				}
				add(name, property, unit, perception.Number(v))
			}
		}
	}
	add("cup", "location", "", perception.Text(state.Cup.Location))
	for room, value := range state.Dirt {
		add(room, "dirt_fraction", "1", perception.Number(value))
	}
	if h.cameraCaptures == nil {
		h.cameraCaptures = map[string]string{}
	}
	captures := map[string]string{}
	for _, camera := range state.Vision.Cameras {
		id := fmt.Sprintf("%s-%s-%d", camera.RunID, camera.ID, camera.Sequence)
		if h.cameraCaptures[camera.ID] == id || camera.RunID != state.RunID || camera.Status == "stale" {
			continue
		}
		observations = append(observations, cameraObservations(camera)...)
		captures[camera.ID] = id
	}
	for _, observation := range observations {
		if _, err := h.recorder.Record(ctx, observation); err != nil {
			return err
		}
		if _, err := h.perception.Ingest(observation, time.Now()); err != nil {
			return err
		}
	}
	for i := 0; i < 32; i++ {
		worked, err := h.perception.ExportTimeline(ctx, h.recorder, time.Now())
		if err != nil {
			return err
		}
		if !worked {
			break
		}
	}
	for name, id := range captures {
		h.cameraCaptures[name] = id
	}
	h.mu.Lock()
	h.recorded += uint64(len(observations))
	h.recordingError = ""
	h.mu.Unlock()
	return nil
}

type cameraEstimate struct {
	Origin     string    `json:"origin"`
	ID         string    `json:"id"`
	RunID      string    `json:"run_id"`
	Sequence   uint64    `json:"sequence"`
	Captured   float64   `json:"captured_at"`
	Status     string    `json:"status"`
	Pose       []float64 `json:"pose"`
	Confidence float64   `json:"confidence"`
	Model      string    `json:"model_sha256"`
	Image      string    `json:"image_sha256"`
	Frame      string    `json:"frame"`
}

func cameraObservations(camera cameraEstimate) []perception.Observation {
	if camera.Captured <= 0 || time.Since(time.Unix(0, int64(camera.Captured*1e9))) > 5*time.Second {
		return nil
	}
	origin, evidenceOrigin, clock := "simulated", "simulated", "HOUSE_SIMULATOR_HOST"
	if camera.Origin == "live" {
		origin, evidenceOrigin, clock = "inferred", "measured", "DEVICE_RECEIVE_TIME"
	}
	rows := []perception.Observation{}
	add := func(property, unit string, value perception.Value) {
		rows = append(rows, perception.Observation{Version: 1,
			ID:      fmt.Sprintf("%s-%s-%s-%d", camera.RunID, camera.ID, property, camera.Sequence),
			Channel: perception.Channel{Source: "house-camera-model", Entity: camera.ID, Property: property, Origin: origin},
			Value:   value, Unit: unit, At: time.Unix(0, int64(camera.Captured*1e9)).UTC(), ClockDomain: clock,
			Epoch: camera.RunID, Sequence: camera.Sequence + 1, ValidForMS: 5000, Quality: "good",
			Model: "house-camera-localization", ModelVersion: camera.Model, Uncertain: true,
			Evidence: []perception.Evidence{{SourceID: camera.ID, Origin: evidenceOrigin, SampleID: camera.Sequence + 1, SHA256: camera.Image, Retained: false}}})
	}
	add("localization_status", "", perception.Text(camera.Status))
	if camera.Frame != "" {
		add("camera_frame", "", perception.Text(camera.Frame))
	}
	add("localization_confidence", "1", perception.Number(camera.Confidence))
	if camera.Status == "estimated" && len(camera.Pose) == 3 {
		for i, property := range []string{"camera_x", "camera_y", "camera_yaw"} {
			unit := "m"
			if i == 2 {
				unit = "rad"
			}
			add(property, unit, perception.Number(camera.Pose[i]))
		}
	}
	return rows
}
