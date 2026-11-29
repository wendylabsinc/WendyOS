package twin

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"log"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

type objectEvidence struct {
	view    *twinrobot.ObjectView
	box     [4]float64
	created time.Time
}

type objectObserver interface {
	placeObserver
	LocateObjectView(*twinrobot.ObjectView, [4]float64) (twinrobot.ObjectTarget, error)
}

type robotFindRequest struct {
	CameraMode string `json:"camera_mode"`
	Serial     string `json:"serial"`
	Query      string `json:"query"`
	Model      string `json:"model,omitempty"`
	Image      []byte `json:"image"`
	Received   int64  `json:"gateway_received_unix_nanos"`
}

type rememberedObjectPosition struct {
	SeenAt         time.Time `json:"seen_at"`
	BearingDegrees float64   `json:"bearing_degrees"` // Positive to the robot's left.
	DistanceMeters float64   `json:"distance_meters"`
}

type robotFindResponse struct {
	Boxes                 [][4]float64              `json:"boxes,omitempty"`
	LastSeen              *rememberedObjectPosition `json:"last_seen,omitempty"`
	RangeMeters           float64                   `json:"range_meters,omitempty"`
	Seen                  bool                      `json:"seen"`
	Navigable             bool                      `json:"navigable"`
	LocalizationAvailable bool                      `json:"localization_available,omitempty"`
	Query                 string                    `json:"query"`
	Model                 string                    `json:"model"`
	Source                string                    `json:"source"`
	Box                   [4]float64                `json:"box,omitempty"`
	EvidenceID            string                    `json:"evidence_id,omitempty"`
	Target                *twinrobot.ObjectTarget   `json:"target,omitempty"`
	Message               string                    `json:"message"`
}

// Only authenticated twin transport can reach this endpoint. Images go to the
// gateway's loopback Ollama runtime; neither callers nor models select a host.
func (s *Server) robotFindObject(w http.ResponseWriter, r *http.Request) {
	client := localVisionClient()
	defer client.CloseIdleConnections()
	s.robotFindObjectUsing(w, r, client)
}

func (s *Server) robotFindObjectUsing(w http.ResponseWriter, r *http.Request, client *http.Client) {
	var q robotFindRequest
	if !decode(w, r, &q, 3<<20) {
		return
	}
	q.Query = strings.TrimSpace(q.Query)
	if q.Query == "" || len(q.Query) > 160 || strings.ContainsFunc(q.Query, unicode.IsControl) || len(q.Model) > 128 {
		respond(w, nil, errors.New("describe one object with 1 to 160 printable characters"))
		return
	}
	if len(q.Image) == 0 || len(q.Image) > 2<<20 {
		respond(w, nil, errors.New("send one bounded Go2 JPEG"))
		return
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(q.Image))
	if err != nil || cfg.Width > 1280 || cfg.Height > 1280 || cfg.Width < 64 || cfg.Height < 64 {
		respond(w, nil, errors.New("invalid Go2 JPEG dimensions"))
		return
	}
	if _, err = jpeg.Decode(bytes.NewReader(q.Image)); err != nil {
		respond(w, nil, errors.New("invalid Go2 JPEG"))
		return
	}
	s.mu.Lock()
	session := s.observers[q.Serial]
	s.mu.Unlock()
	// Seeing the current camera image does not require an active map or robot
	// controller. Their absence prevents a navigable target, not local vision.
	var observer objectObserver
	var view *twinrobot.ObjectView
	var geometryErr error
	if session == nil {
		geometryErr = errors.New("no geometric controller is active; connect robot observations to locate an approach")
	} else {
		observer, _ = session.robot.(objectObserver)
		if observer != nil && q.CameraMode == "go2-front-native-1280x720" && cfg.Width == 1280 && cfg.Height == 720 {
			view, geometryErr = observer.BeginObjectView(q.Received, cfg.Width, cfg.Height)
		} else {
			geometryErr = errors.New("controller or camera mode does not support this object localization preset")
		}
	}
	// Validate the camera receipt before inference, which may itself take seconds.
	visualAt := time.Unix(0, q.Received)
	age := time.Since(visualAt)
	if age < -50*time.Millisecond || age > 3*time.Second {
		visualAt = time.Time{}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 100*time.Second)
	defer cancel()
	// Explicit transport has no environment proxy or redirect path to a remote
	// hosted provider. Model selection is confined to already installed models.
	model, err := selectGo2ObjectVision(ctx, client, q.Model, groundingSocket)
	if err != nil {
		respond(w, nil, err)
		return
	}
	endInference := s.visionPriority.startSearch()
	box, seen, err := model.locate(ctx, q.Image, q.Query)
	endInference()
	var matches multipleObjectMatches
	if errors.As(err, &matches) {
		respond(w, robotFindResponse{Seen: true, Query: q.Query, Model: model.model, Source: model.source, Boxes: matches, Message: matches.Error()}, nil)
		return
	}
	if err != nil {
		respond(w, nil, err)
		return
	}
	out := robotFindResponse{Seen: seen, Query: q.Query, Model: model.model, Source: model.source, Box: box, Message: "No clear match in the current Go2 camera image. No movement was sent."}
	if geometryErr == nil && ctx.Err() == nil {
		if p, valid := observer.PlaceInObjectView(view); valid {
			s.labelSearchView(model, q.Image, p)
		}
	}
	if !seen {
		// Localization can open its own observer. Check the current session
		// after inference because another operator may have aligned it meanwhile.
		s.mu.Lock()
		current := s.observers[q.Serial]
		s.mu.Unlock()
		var state twinrobot.SiteRobotSnapshot
		if current != nil {
			state = current.robot.Status()
			out.LastSeen = s.relativeSighting(state, q.Query)
		}
		if !state.Aligned {
			_, roomErr := s.localizationRooms("")
			out.LocalizationAvailable = roomErr == nil
		}
		respond(w, out, nil)
		return
	}
	out.Message = "Object is visible. "
	if geometryErr != nil {
		s.rememberVisualSighting(q.Serial, q.Query, visualAt)
		out.Message += geometryErr.Error() + ". No navigable target was created."
		respond(w, out, nil)
		return
	}
	target, err := observer.LocateObjectView(view, box)
	recorded := target
	if recorded.CapturedAt.IsZero() {
		recorded = view.RecordedTarget(box)
	}
	if !s.rememberMeasuredObject(q.Query, recorded) {
		s.rememberVisualSighting(q.Serial, q.Query, visualAt)
	}
	if !target.CapturedAt.IsZero() {
		out.RangeMeters = target.RangeMeters
	}
	if err != nil {
		out.Message += err.Error() + ". No navigable target was created."
		respond(w, out, nil)
		return
	}
	token := uuid.NewString()
	session.objectMu.Lock()
	if session.objectEvidence == nil {
		session.objectEvidence = map[string]objectEvidence{}
	}
	for key, ev := range session.objectEvidence {
		if time.Since(ev.created) > 2*time.Minute {
			delete(session.objectEvidence, key)
		}
	}
	if len(session.objectEvidence) >= 16 {
		session.objectMu.Unlock()
		out.Message += "Object evidence cache is full; retry after two minutes."
		respond(w, out, nil)
		return
	}
	session.objectEvidence[token] = objectEvidence{view: view, box: box, created: time.Now()}
	session.objectMu.Unlock()
	out.Navigable = true
	out.EvidenceID = token
	out.Target = &target
	out.Message = "Object found in the Go2 camera with a candidate association to matching measured 3D geometry using the community camera preset (estimated calibration). A stand-off route exists on observed clear floor. No movement was sent. Use go_to_object with this evidence_id to approach; geometry is rechecked at dispatch."
	respond(w, out, nil)
}

func (s *Server) relativeSighting(state twinrobot.SiteRobotSnapshot, query string) *rememberedObjectPosition {
	if state.Disconnected || state.Moving || !state.Pose || !(state.MeasurementsReady || state.IdleMeasurementsReady) {
		return nil
	}
	hint := s.objectSearchHint(state, query)
	if hint == nil || hint.place.SeenUnix <= 0 {
		return nil
	}
	distance, angle := hint.relative(state)
	return &rememberedObjectPosition{SeenAt: time.Unix(hint.place.SeenUnix, int64(hint.place.SeenNanos)).UTC(), DistanceMeters: distance, BearingDegrees: angle * 180 / math.Pi}
}

// Both chat search paths share the room's last-seen index with the map client.
func (s *Server) rememberMeasuredObject(query string, target twinrobot.ObjectTarget) bool {
	name := normalizeObject(query, 160)
	if s.Store == nil || name == "" || target.Frame == "" || target.CapturedAt.IsZero() {
		return false
	}
	if err := s.Store.SaveObject(target.Frame, name, RoomObject{X: target.X, Z: target.Z, SeenUnix: target.CapturedAt.Unix(), SeenNanos: target.CapturedAt.Nanosecond()}); err != nil {
		log.Printf("find %q: location not saved: %v", name, err)
		return false
	}
	return true
}

// objectEvidenceCommand never accepts model coordinates. ExecuteCommand
// atomically revalidates this immutable evidence before claiming motion.
func objectEvidenceCommand(session *robotSession, token string) (twinrobot.Command, error) {
	session.objectMu.Lock()
	defer session.objectMu.Unlock()
	ev, ok := session.objectEvidence[token]
	if !ok || time.Since(ev.created) > 2*time.Minute {
		return twinrobot.Command{}, errors.New("object evidence is missing or expired; use robot_find_object again")
	}
	return twinrobot.Command{Action: "approach_object", ObjectView: ev.view, ObjectBox: ev.box}, nil
}
