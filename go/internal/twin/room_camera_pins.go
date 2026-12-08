package twin

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"
)

// A fixed room camera's object projection is a timestamped sighting. It has no
// navigation authority and never enters the robot's named destination registry.
type roomCameraPins struct {
	Schema   string          `json:"schema"`
	Site     string          `json:"site_id"`
	Revision string          `json:"model_revision"`
	Digest   string          `json:"model_sha256"`
	Pins     []roomCameraPin `json:"pins"`
}

type roomCameraPin struct {
	ID          string   `json:"object_id"`
	Label       string   `json:"label"`
	Calibration string   `json:"calibration_id"`
	Uncertainty *float64 `json:"uncertainty_m"`
	Seen        float64  `json:"last_seen"`
	SeenBasis   string   `json:"last_seen_basis"`
	Expires     float64  `json:"expires_at"`
	Position    struct {
		X        *float64 `json:"x_m"`
		Y        *float64 `json:"y_m"`
		Frame    string   `json:"frame"`
		Site     string   `json:"site_id"`
		Revision string   `json:"model_revision"`
	} `json:"map_position"`
	Source struct {
		Camera        string `json:"camera_id"`
		Frame         string `json:"frame_id"`
		Authenticated bool   `json:"authenticated"`
		Transport     string `json:"transport"`
		Hash          string `json:"sha256"`
		Origin        string `json:"proposal_origin"`
		Proposal      string `json:"proposal_id"`
		Model         string `json:"model,omitempty"`
		ModelChecked  bool   `json:"model_checked,omitempty"`
		RestingOn     string `json:"resting_on,omitempty"`
	} `json:"source"`
}

var roomPerceptionClient = &http.Client{
	Transport:     &http.Transport{},
	Timeout:       2 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (s *Server) roomCameraPins(w http.ResponseWriter, r *http.Request) {
	s.serveRoomCameraPins(w, r, "http://127.0.0.1:18122", "/camera-config/access-token")
}

func (s *Server) serveRoomCameraPins(w http.ResponseWriter, r *http.Request, upstream, tokenFile string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	fail := func(status int, reason string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": reason})
	}
	id := r.PathValue("id")
	if !validID(id) {
		fail(400, "Invalid room ID.")
		return
	}
	raw, err := os.ReadFile(tokenFile)
	token := strings.TrimSpace(string(raw))
	if err != nil || len(token) < 32 || len(token) > 4096 || strings.ContainsFunc(token, unicode.IsSpace) {
		fail(503, "Fixed-camera perception is unavailable.")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, upstream+"/v1/camera-pins/"+strings.ToLower(id), nil)
	if err != nil {
		fail(503, "Fixed-camera perception is unavailable.")
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := roomPerceptionClient.Do(req)
	if err != nil {
		fail(503, "Fixed-camera perception is unavailable.")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fail(503, "Fixed-camera perception has no calibrated feed for this room.")
		return
	}
	const limit = 256 << 10
	raw, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var batch roomCameraPins
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &batch) != nil || batch.Schema != "wendy.room-camera-pins.v1" ||
		batch.Pins == nil || len(batch.Pins) > 128 || !strings.EqualFold(id, batch.Site) {
		fail(502, "Invalid camera observation batch.")
		return
	}
	if err = s.Store.matchesPoseRoom(id, batch.Site+"/"+batch.Revision, batch.Digest); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fail(404, "Room unavailable.")
		} else {
			fail(409, "Camera observations refer to a different scan.")
		}
		return
	}
	now := float64(time.Now().UnixMilli()) / 1000
	live := batch.Pins[:0]
	for _, pin := range batch.Pins {
		if pin.Seen <= 0 || pin.Seen > now || pin.Expires <= now || pin.Expires-pin.Seen > 30.001 {
			continue
		}
		if err := pin.validate(batch); err != nil {
			fail(502, err.Error())
			return
		}
		live = append(live, pin)
	}
	batch.Pins = live
	_ = json.NewEncoder(w).Encode(batch)
}

func (p roomCameraPin) validate(room roomCameraPins) error {
	pos, source := p.Position, p.Source
	cal, err := hex.DecodeString(p.Calibration)
	digest, hashErr := hex.DecodeString(source.Hash)
	if !validID(p.ID) || strings.TrimSpace(p.Label) == "" || len([]rune(p.Label)) > 80 || strings.ContainsFunc(p.Label, unicode.IsControl) {
		return errors.New("Invalid camera object label or ID.")
	}
	if err != nil || len(cal) != 32 || pos.Frame != "site" || pos.Site != room.Site || pos.Revision != room.Revision {
		return errors.New("Camera projection calibration does not match the scan.")
	}
	if pos.X == nil || pos.Y == nil || math.Abs(*pos.X) > 1000 || math.Abs(*pos.Y) > 1000 || p.Uncertainty == nil || *p.Uncertainty <= 0 {
		return errors.New("Invalid camera projection or uncertainty.")
	}
	if p.SeenBasis != "gateway_receive_time" || !source.Authenticated || (source.Transport != "authenticated-lan" && source.Transport != "wendycom-relay") ||
		hashErr != nil || len(digest) != 32 || !validID(source.Camera) || !strings.HasPrefix(source.Frame, source.Camera+":") ||
		len(source.Frame) <= len(source.Camera)+1 || len(source.Frame) > 256 {
		return errors.New("Camera projection is missing a physical frame receipt.")
	}
	if source.Proposal == "" || (source.Origin != "detector" && source.Origin != "vision_model") {
		return errors.New("Camera projection is missing detector or model evidence.")
	}
	return nil
}
