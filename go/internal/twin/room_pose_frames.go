package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// SensorLink permits an 8 MiB packed frame. Allow its base64 form plus the
// room identity and capture metadata on the native frame endpoints.
const maxRoomCameraFrameBytes = 12 << 20

type roomCameraFrame struct {
	Status   string
	Frame    string
	Digest   string `json:"room_sha256"`
	Camera   string
	Source   string
	RunID    string `json:"run_id"`
	Sequence *int64
	Captured float64 `json:"captured_at"`
	Expires  float64 `json:"expires_at"`
	Preview  string
}

// Both snapshot and stream validate the worker observation against the current
// stored mesh. A removal or revision change takes effect on the next read.
func (s *Server) readRoomCameraFrame(ctx context.Context, id, worker string) (roomCameraFrame, []byte, *roomWorkerFailure) {
	var frame roomCameraFrame
	body, fail := readRoomWorker(ctx, worker+"/api/camera/frame", maxRoomCameraFrameBytes)
	if fail != nil {
		return frame, nil, fail
	}
	if json.Unmarshal(body, &frame) != nil {
		return frame, nil, &roomWorkerFailure{502, "Invalid localization response."}
	}
	if frame.Status != "observing" || !freshCameraTimes(frame.Captured, frame.Expires) {
		return frame, nil, &roomWorkerFailure{503, "Waiting for a fresh camera frame."}
	}
	if frame.Camera == "" || frame.Source == "" || frame.RunID == "" || frame.Sequence == nil || *frame.Sequence < 0 || !strings.HasPrefix(frame.Preview, "data:image/jpeg;base64,/9j/") {
		return frame, nil, &roomWorkerFailure{502, "Invalid physical camera preview."}
	}
	if fail := s.checkPoseRoom(id, frame.Frame, frame.Digest); fail != nil {
		return frame, nil, fail
	}
	return frame, body, nil
}

func (s *Server) serveRoomFrames(w http.ResponseWriter, r *http.Request, id, worker string, stream bool) {
	frame, body, fail := s.readRoomCameraFrame(r.Context(), id, worker)
	if fail != nil {
		fail.reply(w)
		return
	}
	if !stream {
		_, _ = w.Write(body)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	if r.Method == http.MethodHead {
		return
	}
	controller := http.NewResponseController(w)
	// The worker keeps the latest physical exposure. A slow connection cannot
	// accumulate pending frames here. Its next poll always gets the newest one.
	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()
	source, camera, run, revision, digest := frame.Source, frame.Camera, frame.RunID, frame.Frame, frame.Digest
	var sent int64 = -1
	var captured float64
	var event bytes.Buffer
	for {
		seq := *frame.Sequence
		if frame.Source != source || frame.Camera != camera || frame.RunID != run || frame.Frame != revision || frame.Digest != digest ||
			seq < sent || (seq == sent && frame.Captured != captured) || (seq > sent && frame.Captured <= captured) {
			return
		}
		if seq > sent {
			if !freshCameraTimes(frame.Captured, frame.Expires) {
				return
			}
			deadline := time.Now().Add(2 * time.Second)
			expires := time.UnixMicro(int64(frame.Expires * 1e6))
			if expires.Before(deadline) {
				deadline = expires
			}
			_ = controller.SetWriteDeadline(deadline)
			event.Reset()
			event.WriteString("data: ")
			if json.Compact(&event, body) != nil {
				return
			}
			event.WriteString("\n\n")
			if _, err := w.Write(event.Bytes()); err != nil {
				return
			}
			if err := controller.Flush(); err != nil {
				return
			}
			_ = controller.SetWriteDeadline(time.Time{})
			sent, captured = seq, frame.Captured
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
		frame, body, fail = s.readRoomCameraFrame(r.Context(), id, worker)
		if fail != nil {
			return
		}
	}
}
