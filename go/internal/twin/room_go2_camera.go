package twin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type roomGo2CameraPreview struct {
	Status   string  `json:"status"`
	Source   string  `json:"source"`
	Serial   string  `json:"serial,omitempty"`
	Name     string  `json:"name,omitempty"`
	Observed float64 `json:"observed_at,omitempty"`
	Expires  float64 `json:"expires_at,omitempty"`
	Preview  string  `json:"preview,omitempty"`
	Reason   string  `json:"reason,omitempty"`
}

// Each viewer reads the latest decoded keyframe from a single subscription to
// the paired Go2. A viewer reconnect or a slow browser does not restart video.
type go2PreviewFeed struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	idle    *time.Timer
	changed chan struct{}
	frame   roomGo2CameraPreview
	serial  string
}

func (s *Server) getPreviewFeed(robot *pb.UnitreeRobot, decode func(context.Context, []byte) ([]byte, error)) *go2PreviewFeed {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	f := s.previewFeed
	if f != nil && f.serial == robot.Serial && f.ctx.Err() == nil {
		f.idle.Reset(20 * time.Second)
		return f
	}
	if f != nil {
		f.cancel()
	}
	parent := s.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	f = &go2PreviewFeed{ctx: ctx, cancel: cancel, serial: robot.Serial, changed: make(chan struct{}), frame: roomGo2CameraPreview{Status: "unavailable", Source: "physical", Serial: robot.Serial, Name: robot.Name, Reason: "Waiting for a fresh Go2 camera frame."}}
	f.idle = time.AfterFunc(20*time.Second, cancel)
	s.previewFeed = f
	go s.streamPreview(f, decode)
	return f
}

func (s *Server) streamPreview(f *go2PreviewFeed, decode func(context.Context, []byte) ([]byte, error)) {
	defer f.cancel()
	defer f.idle.Stop()
	started := time.Now()
	stream, err := pb.NewWendyUnitreeRobotServiceClient(s.Conn).Stream(f.ctx, &pb.UnitreeStreamRequest{Serial: f.serial, Video: true})
	if err != nil {
		return
	}
	watchdog := time.AfterFunc(8*time.Second, f.cancel)
	defer watchdog.Stop()
	var last time.Time
	for {
		m, err := stream.Recv()
		if err != nil {
			return
		}
		v := m.GetVideo()
		if v == nil || len(v.Annexb) == 0 || len(v.Annexb) > 2<<20 || !unitree.IsH264Keyframe(v.Annexb) {
			continue
		}
		at := time.Unix(0, v.ReceivedUnixNanos)
		if at.Before(started) || !at.After(last) || at.After(time.Now()) || time.Since(at) > 4*time.Second {
			continue
		}
		jpeg, err := decode(f.ctx, v.Annexb)
		expires := at.Add(4 * time.Second)
		if err != nil || len(jpeg) == 0 || !time.Now().Before(expires) {
			continue
		}
		last = at
		data := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpeg)
		f.mu.Lock()
		f.frame.Status, f.frame.Reason, f.frame.Preview = "observing", "", data
		f.frame.Observed, f.frame.Expires = float64(at.UnixMilli())/1000, float64(expires.UnixMilli())/1000
		close(f.changed)
		f.changed = make(chan struct{})
		f.mu.Unlock()
		watchdog.Reset(8 * time.Second)
	}
}

func (f *go2PreviewFeed) latest(ctx context.Context) roomGo2CameraPreview {
	for {
		f.mu.Lock()
		frame, changed := f.frame, f.changed
		f.mu.Unlock()
		if frame.Preview != "" && frame.Expires > float64(time.Now().UnixMilli())/1000 {
			return frame
		}
		select {
		case <-changed:
			continue
		case <-ctx.Done():
		case <-f.ctx.Done():
			// The final sample may have been published while the stream closed.
			f.mu.Lock()
			frame = f.frame
			f.mu.Unlock()
			if frame.Preview != "" && frame.Expires > float64(time.Now().UnixMilli())/1000 {
				return frame
			}
		}
		return roomGo2CameraPreview{Status: "unavailable", Source: "physical", Name: frame.Name, Serial: f.serial, Reason: "Waiting for a fresh Go2 camera frame."}
	}
}

func (s *Server) roomGo2Camera(decode func(context.Context, []byte) ([]byte, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		out := roomGo2CameraPreview{Status: "unavailable", Source: "physical"}
		defer func() { _ = json.NewEncoder(w).Encode(out) }()
		id := r.PathValue("id")
		if !validID(id) {
			w.WriteHeader(400)
			out.Reason = "Invalid room ID."
			return
		}
		if _, _, err := s.Store.poseRoomIdentity(id); err != nil {
			w.WriteHeader(404)
			out.Reason = "Saved room unavailable."
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		robot, err := s.connectedGo2(ctx)
		if err != nil {
			out.Reason = err.Error()
			return
		}
		out = s.getPreviewFeed(robot, decode).latest(ctx)
	}
}
