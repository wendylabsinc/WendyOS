package backend

import (
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/recording"
)

type visualCameraFrame struct {
	SampleID                  uint64 `json:"sample_id"`
	AgentCaptureRealtimeNanos uint64 `json:"agent_capture_realtime_nanos"`
	NativeClockDomain         string `json:"native_clock_domain"`
	NativeTimestampNanos      int64  `json:"native_timestamp_nanos"`
}

func cameraPositionDetail(p recording.CameraFramePosition) string {
	point := p.PositionMeters
	position := fmt.Sprintf("Estimated camera position (m) · X %g · Y %g · Z %g", point.X, point.Y, point.Z)
	if p.UncertaintyMeters != nil {
		position += fmt.Sprintf(" · ±%g m", *p.UncertaintyMeters)
	}
	reference := p.SourceID
	if p.SampleID != 0 {
		reference += fmt.Sprintf(" · sample %d", p.SampleID)
	}
	if p.NativeTimestampNanos != nil {
		reference += fmt.Sprintf(" · RTP %d ns", *p.NativeTimestampNanos)
	}
	if p.Estimator != "" {
		position += "\nEstimator · " + p.Estimator
	}
	return fmt.Sprintf("%s\nRoom %s · model %s\n%s · captured %d ns", position, p.RoomID, p.ModelRevision, reference, p.AgentCaptureRealtimeNanos)
}

// Camera indexes and application records are separate files. Join them after
// both have been read. The estimate's own event remains visible even when the
// frame was dropped or was outside the recording window.
func (v *VisualSnapshot) attachCameraPositions() {
	type key struct {
		source     string
		capture    uint64
		sample     uint64
		native     int64
		withNative bool
	}
	keyForEstimate := func(p *recording.CameraFramePosition) key {
		k := key{source: p.SourceID, capture: p.AgentCaptureRealtimeNanos, sample: p.SampleID}
		if p.NativeTimestampNanos != nil {
			k.native, k.withNative = *p.NativeTimestampNanos, true
		}
		return k
	}
	// Only index keys an estimator actually supplied. Repeated index rows
	// are ambiguous even when they have identical episode timestamps.
	const missing, ambiguous = -1, -2
	index := make(map[key]int)
	for _, s := range v.Samples {
		if p := s.estimatedPosition; p != nil {
			index[keyForEstimate(p)] = missing
		}
	}
	if len(index) == 0 {
		return
	}
	add := func(k key, row int) {
		if previous, wanted := index[k]; wanted {
			if previous == missing {
				index[k] = row
			} else {
				index[k] = ambiguous
			}
		}
	}
	for row, s := range v.Samples {
		f := s.cameraIndex
		if f == nil || f.AgentCaptureRealtimeNanos == 0 {
			continue
		}
		k := key{source: s.Track, capture: f.AgentCaptureRealtimeNanos, sample: f.SampleID}
		if k.sample != 0 {
			add(k, row)
		}
		k.withNative, k.native = true, f.NativeTimestampNanos
		if f.NativeClockDomain == recording.UnitreeVideoClock {
			if k.sample != 0 {
				add(k, row)
			}
			k.sample = 0
			add(k, row)
		}
	}
	details := make(map[int][]string)
	for _, s := range v.Samples {
		p := s.estimatedPosition
		if p == nil {
			continue
		}
		if row := index[keyForEstimate(p)]; row >= 0 {
			frame := v.Samples[row].cameraIndex
			if p.MatchesFrame(v.Samples[row].Track, frame.SampleID, frame.AgentCaptureRealtimeNanos, frame.NativeClockDomain, frame.NativeTimestampNanos) {
				details[row] = append(details[row], s.Track+"\n"+s.Detail)
			}
		}
	}
	for row, estimates := range details {
		v.Samples[row].Detail += "\n" + strings.Join(estimates, "\n")
	}
}
