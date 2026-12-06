package twin

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

type placeObserver interface {
	BeginObjectView(int64, int, int) (*twinrobot.ObjectView, error)
	PlaceInObjectView(*twinrobot.ObjectView) (twinrobot.CameraPlacePosition, bool)
}

func (s *Server) saveCameraPlace(label string, p twinrobot.CameraPlacePosition) {
	if err := s.Store.SaveRecognizedPlace(p.Frame, label, RoomObject{X: p.X, Z: p.Z, SeenUnix: p.Captured.Unix()}); err != nil {
		log.Printf("place %q: viewpoint not saved: %v", label, err)
	}
}

// Snapshot labeling is opportunistic. Search inference has priority over it
// and can cancel it when the two requests reach the gateway concurrently.
type visionPriority struct {
	mu         sync.Mutex
	searches   int
	background context.CancelFunc
}

func (v *visionPriority) startSearch() func() {
	v.mu.Lock()
	v.searches++
	if v.background != nil {
		v.background()
	}
	v.mu.Unlock()
	return func() {
		v.mu.Lock()
		v.searches--
		v.mu.Unlock()
	}
}

func (v *visionPriority) trySnapshot(parent context.Context) (context.Context, func(), bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.searches > 0 || v.background != nil {
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	v.background = cancel
	return ctx, func() {
		v.mu.Lock()
		cancel()
		v.background = nil
		v.mu.Unlock()
	}, true
}

type placeVision interface {
	recognizePlace(context.Context, []byte) (string, error)
}

// Reuse the search frame and the robot position verified for that capture.
// The next detector request can preempt this job before sending inference.
func (s *Server) labelSearchView(vision placeVision, image []byte, p twinrobot.CameraPlacePosition) {
	if s.Context == nil || s.Store == nil {
		return
	}
	ctx, finish, ok := s.visionPriority.trySnapshot(s.Context)
	if !ok {
		return
	}
	go func() {
		defer finish()
		label, err := vision.recognizePlace(ctx, image)
		if err == nil && label != "" && ctx.Err() == nil {
			s.saveCameraPlace(label, p)
		}
	}()
}

type placeSnapshot struct {
	Serial   string `json:"serial"`
	Image    []byte `json:"image"`
	Received int64  `json:"gateway_received_unix_nanos"`
}

func localVisionClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 95 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("local model redirect refused") }}
}

func (s *Server) robotSnapshotPlace(w http.ResponseWriter, r *http.Request) {
	client := localVisionClient()
	defer client.CloseIdleConnections()
	s.robotSnapshotPlaceUsing(w, r, client)
}

func (s *Server) robotSnapshotPlaceUsing(w http.ResponseWriter, r *http.Request, client *http.Client) {
	// No queue: a busy gateway skips this optional observation.
	ctx, finish, ok := s.visionPriority.trySnapshot(r.Context())
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	defer finish()
	var q placeSnapshot
	if !decode(w, r, &q, 3<<20) {
		return
	}
	s.mu.Lock()
	session := s.observers[q.Serial]
	s.mu.Unlock()
	if session == nil || s.Store == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	observer, ok := session.robot.(placeObserver)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(q.Image))
	if err != nil || cfg.Width < 64 || cfg.Height < 64 || cfg.Width > 1280 || cfg.Height > 1280 || len(q.Image) > 2<<20 {
		http.Error(w, "invalid Go2 snapshot", http.StatusBadRequest)
		return
	}
	view, err := observer.BeginObjectView(q.Received, cfg.Width, cfg.Height)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if _, err := jpeg.Decode(bytes.NewReader(q.Image)); err != nil {
		http.Error(w, "invalid Go2 JPEG", http.StatusBadRequest)
		return
	}
	model, err := selectVisionModel(ctx, client, 11434, "")
	if err == nil {
		label, err := model.recognizePlace(ctx, q.Image)
		if err == nil && label != "" && ctx.Err() == nil {
			if p, valid := observer.PlaceInObjectView(view); valid {
				s.saveCameraPlace(label, p)
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
