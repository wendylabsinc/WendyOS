package recording

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree/identity"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
)

const CameraFramePositionSchema = "wendy.camera-frame-position.v1"
const UnitreeVideoClock = identity.VideoClock

type PositionMeters struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	Z float64 `json:"z"`
}

// CameraFramePosition estimates the camera's optical center for one image, in
// right-handed, Y-up room coordinates. The source and exact capture timestamp
// identify its camera index entry together with the sample ID or Go2 RTP time.
type CameraFramePosition struct {
	SourceID                  string         `json:"source_id"`
	SampleID                  uint64         `json:"sample_id,omitempty"`
	AgentCaptureRealtimeNanos uint64         `json:"agent_capture_realtime_nanos"`
	NativeTimestampNanos      *int64         `json:"native_timestamp_nanos,omitempty"`
	RoomID                    string         `json:"room_id"`
	ModelRevision             string         `json:"model_revision"`
	PositionMeters            PositionMeters `json:"position_m"`
	// Estimated positional uncertainty radius in metres. Omit when unknown.
	UncertaintyMeters *float64 `json:"uncertainty_m,omitempty"`
	Estimator         string   `json:"estimator,omitempty"`
}

func (p CameraFramePosition) validate() error {
	if p.SourceID == "" || len(p.SourceID) > 256 || strings.TrimSpace(p.SourceID) != p.SourceID || p.AgentCaptureRealtimeNanos == 0 || p.AgentCaptureRealtimeNanos > math.MaxInt64 {
		return errors.New("camera frame position requires a source and exact capture timestamp")
	}
	if p.NativeTimestampNanos != nil {
		if _, ok := identity.FrontCameraSerial(p.SourceID); !ok || *p.NativeTimestampNanos < 0 {
			return errors.New("native camera timestamps require a paired Go2 front camera and nonnegative RTP time")
		}
	} else if p.SampleID == 0 {
		return errors.New("camera frame position requires a sample ID or a paired Go2 frame's native timestamp")
	}
	for _, id := range []string{p.RoomID, p.ModelRevision} {
		value, err := uuid.Parse(id)
		if len(id) != 36 || err != nil || value == uuid.Nil {
			return errors.New("camera frame position requires a room UUID and a model revision UUID")
		}
	}
	for _, coordinate := range []float64{p.PositionMeters.X, p.PositionMeters.Y, p.PositionMeters.Z} {
		if math.IsNaN(coordinate) || math.IsInf(coordinate, 0) {
			return errors.New("camera frame position requires finite x, y and z coordinates in metres")
		}
	}
	if u := p.UncertaintyMeters; u != nil && (math.IsNaN(*u) || math.IsInf(*u, 0) || *u < 0) {
		return errors.New("camera frame position uncertainty must be finite and nonnegative")
	}
	if len(p.Estimator) > 256 {
		return errors.New("camera frame position estimator exceeds 256 bytes")
	}
	return nil
}

// Record returns the durable envelope for an estimate. Repeated publication of
// the same estimate uses the same ID. The input reference also makes the frame
// available to existing recording consumers.
func (p CameraFramePosition) Record() (*pb.Record, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	id := sha256.Sum256(payload)
	record := &pb.Record{Id: hex.EncodeToString(id[:]), Payload: payload}
	if p.SampleID != 0 {
		record.Inputs = []*pb.SampleRef{{SourceId: p.SourceID, SampleId: p.SampleID}}
	}
	return record, nil
}

// DecodeCameraFramePosition checks the coordinates and verifies the envelope
// refers to the same camera sample as the annotation.
func DecodeCameraFramePosition(record *pb.Record) (CameraFramePosition, error) {
	// Missing or null coordinates must remain distinguishable from the room origin.
	p := CameraFramePosition{PositionMeters: PositionMeters{math.NaN(), math.NaN(), math.NaN()}}
	if err := json.Unmarshal(record.GetPayload(), &p); err != nil {
		return CameraFramePosition{}, err
	}
	if err := p.validate(); err != nil {
		return CameraFramePosition{}, err
	}
	refs := record.GetInputs()
	if p.SampleID == 0 && len(refs) != 0 {
		return CameraFramePosition{}, errors.New("native camera position has no input sample ID")
	}
	if p.SampleID != 0 && (len(refs) != 1 || refs[0].GetSourceId() != p.SourceID || refs[0].GetSampleId() != p.SampleID) {
		return CameraFramePosition{}, errors.New("camera frame position requires one matching input sample")
	}
	return p, nil
}

// MatchesFrame compares this annotation with an episode camera index entry.
// The native Go2 video API exposes the RTP and gateway times but no sample ID.
func (p CameraFramePosition) MatchesFrame(sourceID string, sampleID, agentCaptureRealtimeNanos uint64, nativeClockDomain string, nativeTimestampNanos int64) bool {
	if p.SourceID != sourceID || p.AgentCaptureRealtimeNanos != agentCaptureRealtimeNanos || (p.SampleID != 0 && p.SampleID != sampleID) {
		return false
	}
	if p.NativeTimestampNanos != nil {
		return nativeClockDomain == UnitreeVideoClock && *p.NativeTimestampNanos == nativeTimestampNanos
	}
	return p.SampleID != 0
}
