package twin

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"math"
	"net/http"
	"regexp"
	"time"
)

func (s *Server) g1CameraSession() *robotSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.g1Camera == nil {
		s.g1Camera = &robotSession{}
	}
	return s.g1Camera
}

var g1Drink = regexp.MustCompile(`^[a-z0-9_-]{1,30}$`)

type g1TaskRequest struct {
	robotTaskRequest
	Frame string  `json:"frame"`
	Kind  string  `json:"kind,omitempty"`
	Drink string  `json:"drink,omitempty"`
	Arm   string  `json:"arm,omitempty"`
	X     float64 `json:"x,omitempty"`
	Z     float64 `json:"z,omitempty"`
}

func (s *Server) g1Task(w http.ResponseWriter, r *http.Request) {
	var q g1TaskRequest
	if !decode(w, r, &q, 8192) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	c := s.G1
	if c == nil {
		if q.Operation == "inspect" {
			respond(w, map[string]any{"configured": false}, nil)
		} else {
			respond(w, nil, errors.New("G1 mapper is not configured"))
		}
		return
	}
	if q.Operation == "inspect" && q.Frame == "" {
		respond(w, map[string]any{"configured": true}, nil)
		return
	}
	if q.Operation == "renew" || q.Operation == "stop" || q.Operation == "status" {
		out, err := c.operation(q.ID, q.Operation)
		respond(w, out, err)
		return
	}
	room, err := s.Store.Frame(q.Frame)
	if err != nil {
		respond(w, nil, err)
		return
	}
	full, err := s.Store.assets(room)
	if err != nil || len(full.Model) == 0 {
		respond(w, nil, errors.New("G1 requires the saved room model"))
		return
	}
	sha := fmt.Sprintf("%x", sha256.Sum256(full.Model))
	if q.Operation == "floor" || q.Operation == "floor-target" {
		floor, e := c.floor(r.Context(), room.Site.ID, room.Site.ModelRevision, sha)
		if e != nil {
			respond(w, nil, e)
			return
		}
		if q.Operation == "floor" {
			respond(w, floor, nil)
			return
		}
		if !floor.contains([2]float64{q.X, -q.Z}) {
			respond(w, nil, errors.New("Choose green floor outside the exclusions"))
			return
		}
		session := s.g1CameraSession()
		session.cameraTargetMu.Lock()
		if session.cameraTargets == nil {
			session.cameraTargets = map[string]cameraFloorTarget{}
		}
		for key, target := range session.cameraTargets {
			if time.Now().After(target.expires) {
				delete(session.cameraTargets, key)
			}
		}
		if len(session.cameraTargets) >= 16 {
			session.cameraTargetMu.Unlock()
			respond(w, nil, errors.New("Too many floor previews"))
			return
		}
		id := uuid.NewString()
		session.cameraTargets[id] = cameraFloorTarget{view: cameraTargetView{frame: q.Frame}, point: RoomObject{X: q.X, Z: q.Z}, expires: time.Now().Add(30 * time.Second)}
		session.cameraTargetMu.Unlock()
		respond(w, map[string]any{"camera_target": id, "x": q.X, "z": q.Z}, nil)
		return
	}
	if q.Operation == "inspect" {
		p, m, err := c.states(r.Context())
		if err != nil {
			respond(w, nil, err)
			return
		}
		readiness := g1Readiness(p, m, room.Site.ID, room.Site.ModelRevision, sha, true)
		reason := ""
		if readiness != nil {
			reason = readiness.Error()
		}
		respond(w, map[string]any{"configured": true, "ready": readiness == nil, "reason": reason, "pose": p, "mapper": m, "doorway": c.doorHTTP != nil}, nil)
		return
	}
	if q.Operation == "recover" {
		c.mu.Lock()
		busy := false
		if c.active != nil {
			select {
			case <-c.active.done:
			default:
				busy = true
			}
		}
		busy = busy || c.recovering
		if !busy {
			c.recovering = true
		}
		c.mu.Unlock()
		if busy {
			respond(w, nil, ErrRobotBusy)
			return
		}
		defer func() { c.mu.Lock(); c.recovering = false; c.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		// Recovery only changes map alignment. It cannot issue mapper motion.
		var out map[string]any
		err = c.call(ctx, "pose", c.posePath("/auto-calibrate", "/v1/g1-auto-calibrate"), map[string]any{"site_id": room.Site.ID, "model_revision": room.Site.ModelRevision, "model_sha256": sha}, &out)
		respond(w, out, err)
		return
	}
	if q.Operation != "start" || !q.AreaClear || len(q.ID) < 8 || len(q.ID) > 100 || len(q.Tasks) != 1 {
		respond(w, nil, errors.New("Choose one G1 task, confirm the area is clear and supply a unique request ID"))
		return
	}
	if err = validTasks(q.Tasks); err != nil {
		respond(w, nil, err)
		return
	}
	if q.Kind == "" {
		q.Kind = "walk"
	}
	if q.Drink == "" {
		q.Drink = "current"
	}
	if q.Arm == "" {
		q.Arm = "left"
	}
	if (q.Kind != "walk" && q.Kind != "fetch") || !g1Drink.MatchString(q.Drink) || (q.Arm != "left" && q.Arm != "right") {
		respond(w, nil, errors.New("Invalid G1 task kind, drink or arm"))
		return
	}
	task := q.Tasks[0]
	if task.Barks != 0 || task.Doorway != nil || task.Query != "" {
		respond(w, nil, errors.New("G1 supports saved-place and floor targets; object searches and barks require Go2"))
		return
	}
	var point RoomObject
	if task.CameraTarget != "" {
		command, e := s.cameraTargetCommand(r.Context(), s.g1CameraSession(), q.Frame, task.CameraTarget)
		err = e
		point = RoomObject{X: command.X, Z: command.Z}
	} else if task.Destination != "" {
		name, p, e := room.namedWaypoint(task.Destination)
		err = e
		point = p
		if err == nil && name == "" {
			point, err = room.recognizedDestination(task.Destination)
		}
	} else {
		err = errors.New("G1 needs a saved destination or fresh camera target")
	}
	if err != nil {
		respond(w, nil, err)
		return
	}
	floor, err := c.floor(r.Context(), room.Site.ID, room.Site.ModelRevision, sha)
	if err != nil {
		respond(w, nil, err)
		return
	}
	if !floor.contains([2]float64{point.X, -point.Z}) {
		respond(w, nil, errors.New("G1 destination is outside clear room floor"))
		return
	}
	parent := s.Context
	if parent == nil {
		parent = context.Background()
	}
	var out robotTaskStatus
	err = s.Store.withFrame(q.Frame, func() error {
		var startErr error
		out, startErr = c.start(parent, q.ID, q.Frame, sha, q.Kind, q.Drink, q.Arm, [2]float64{point.X, -point.Z}, task)
		return startErr
	})
	respond(w, out, err)
}

type g1Floor struct {
	ReadOnly bool         `json:"read_only"`
	SiteID   string       `json:"site_id"`
	Revision string       `json:"model_revision"`
	SHA      string       `json:"model_sha256"`
	Green    [][3]float64 `json:"green_rows"`
	Red      [][3]float64 `json:"red_rows"`
	Cell     float64      `json:"cell_m"`
}

func (c *G1Controller) floor(ctx context.Context, id, revision, sha string) (g1Floor, error) {
	var out g1Floor
	err := c.call(ctx, "pose", c.posePath("/floor-colors", "/v1/console/g1-floor-colors"), nil, &out)
	if err != nil {
		return out, err
	}
	if !out.ReadOnly || out.SiteID != id || out.Revision != revision || out.SHA != sha || out.Cell <= 0 || out.Cell > 1 || math.IsNaN(out.Cell) || len(out.Green)+len(out.Red) > 20000 {
		return out, errors.New("Invalid G1 floor map")
	}
	for _, rows := range [][][3]float64{out.Green, out.Red} {
		for _, row := range rows {
			for _, v := range row {
				if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 100 {
					return out, errors.New("Invalid G1 floor coordinates")
				}
			}
			if row[2] < row[0] {
				return out, errors.New("Invalid G1 floor span")
			}
		}
	}
	return out, nil
}
func (f g1Floor) contains(p [2]float64) bool {
	if math.IsNaN(p[0]) || math.IsNaN(p[1]) {
		return false
	}
	inside := func(rows [][3]float64) bool {
		for _, r := range rows {
			if p[0] >= r[0] && p[0] < r[2] && p[1] >= r[1] && p[1] < r[1]+f.Cell {
				return true
			}
		}
		return false
	}
	return inside(f.Green) && !inside(f.Red)
}
