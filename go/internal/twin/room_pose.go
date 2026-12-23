package twin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// The inference worker owns model weights. Only the twin can establish whether
// a worker result belongs to a room that is still present on this gateway.
var poseWorkerClient = &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (s *Store) matchesPoseRoom(id, frame, digest string) error {
	if !validID(id) || len(digest) != sha256.Size*2 {
		return errRoomFrameChanged
	}
	savedFrame, savedHash, err := s.poseRoomIdentity(id)
	if err != nil {
		return err
	}
	if !strings.EqualFold(frame, savedFrame) || digest != savedHash {
		return errRoomFrameChanged
	}
	return nil
}

func (s *Store) poseRoomIdentity(id string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, err := s.roomSnapshot(id)
	if err != nil {
		return "", "", err
	}
	room := &entry.room
	if room.Removed || !room.HasModel {
		return "", "", errRoomFrameChanged
	}
	path, err := s.roomAssetPath(*room, ".usdz")
	if err != nil {
		return "", "", err
	}
	file, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", "", err
	}
	change, reliable := roomFileChange(info)
	if entry.poseModelInfo == nil || !reliable || entry.poseModelChange != change || !os.SameFile(info, entry.poseModelInfo) || info.Size() != entry.poseModelInfo.Size() || !info.ModTime().Equal(entry.poseModelInfo.ModTime()) {
		hash := sha256.New()
		if _, err = io.Copy(hash, file); err != nil {
			return "", "", err
		}
		entry.poseModelHash, entry.poseModelInfo, entry.poseModelChange = hex.EncodeToString(hash.Sum(nil)), info, change
	}
	return room.Site.ID + "/" + room.Site.ModelRevision, entry.poseModelHash, nil
}

type roomWorkerFailure struct {
	code   int
	reason string
}

func (e *roomWorkerFailure) reply(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.code)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "unavailable", "reason": e.reason})
}

func readRoomWorker(ctx context.Context, address string, limit int64) ([]byte, *roomWorkerFailure) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, &roomWorkerFailure{503, "Camera worker unavailable."}
	}
	resp, err := poseWorkerClient.Do(req)
	if err != nil {
		return nil, &roomWorkerFailure{503, "Camera worker unavailable."}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &roomWorkerFailure{503, "Waiting for a fresh observation in this room."}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, &roomWorkerFailure{503, "Waiting for a fresh observation in this room."}
	}
	return body, nil
}

func freshCameraTimes(captured, expires float64) bool {
	now := float64(time.Now().UnixMicro()) / 1e6
	return captured > 0 && captured <= now && now < expires && expires-captured <= 10
}

func (s *Server) checkPoseRoom(id, frame, digest string) *roomWorkerFailure {
	err := s.Store.matchesPoseRoom(id, frame, digest)
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return &roomWorkerFailure{404, "Room unavailable."}
	}
	return &roomWorkerFailure{409, "The localization data and the saved room differ."}
}

func (s *Server) roomPoseHandler(worker string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		fail := func(status int, reason string) {
			(&roomWorkerFailure{status, reason}).reply(w)
		}
		id := r.PathValue("id")
		if !validID(id) {
			fail(400, "Invalid room ID.")
			return
		}
		var path string
		status := "estimate"
		limit := int64(3 << 20)
		switch r.PathValue("reading") {
		case "preview":
			path = "/room.json"
			limit = 32 << 20
		case "camera":
			path = "/api/pose"
		case "frame", "frames":
			s.serveRoomFrames(w, r, id, worker, r.PathValue("reading") == "frames")
			return
		case "people":
			path, status, limit = "/api/camera-people", "observing", 32<<10
		default:
			http.NotFound(w, r)
			return
		}
		body, failure := readRoomWorker(r.Context(), worker+path, limit)
		if failure != nil {
			failure.reply(w)
			return
		}
		var record struct {
			Status          string
			Frame           string
			CoordinateFrame string  `json:"coordinate_frame"`
			SiteID          string  `json:"site_id"`
			RoomHash        string  `json:"room_sha256"`
			ModelHash       string  `json:"model_sha256"`
			PoseMode        string  `json:"pose_mode"`
			Captured        float64 `json:"captured_at"`
			Expires         float64 `json:"expires_at"`
		}
		if err := json.Unmarshal(body, &record); err != nil {
			fail(502, "Invalid localization response.")
			return
		}
		unverified := record.Status == "unverified" && (path == "/api/pose" || path == "/api/camera-people")
		if record.PoseMode != "" && record.PoseMode != "corroborated" && !(path == "/api/pose" && record.PoseMode == "ml_only") {
			fail(502, "Unsupported localization mode for this observation.")
			return
		}
		frame, digest := record.Frame, record.RoomHash
		if path == "/room.json" {
			frame, digest = record.CoordinateFrame, record.ModelHash
			if !strings.EqualFold(record.SiteID, id) {
				fail(409, "The preview belongs to a different room.")
				return
			}
		} else {
			if (!unverified && record.Status != status) || !freshCameraTimes(record.Captured, record.Expires) {
				fail(503, "Waiting for a fresh camera frame.")
				return
			}
		}
		if failure := s.checkPoseRoom(id, frame, digest); failure != nil {
			failure.reply(w)
			return
		}

		if unverified {
			// A fresh exposure can be unsuitable for localization. Only expose its
			// identity and reason, even if a worker also sent tentative coordinates.
			var observation struct {
				Camera     string `json:"camera"`
				Source     string `json:"source"`
				RunID      string `json:"run_id"`
				Sequence   *int64 `json:"sequence"`
				Reason     string `json:"reason"`
				ReasonCode string `json:"reason_code"`
			}
			if json.Unmarshal(body, &observation) != nil || observation.Camera == "" || observation.Source == "" ||
				observation.RunID == "" || observation.Sequence == nil || *observation.Sequence < 0 ||
				observation.Reason == "" || observation.ReasonCode == "" {
				fail(502, "Invalid unverified camera observation.")
				return
			}
			result := map[string]any{
				"status": record.Status, "frame": frame, "room_sha256": digest, "camera": observation.Camera,
				"source": observation.Source, "run_id": observation.RunID, "sequence": *observation.Sequence,
				"captured_at": record.Captured, "expires_at": record.Expires,
				"reason": observation.Reason, "reason_code": observation.ReasonCode,
			}
			if record.PoseMode != "" {
				result["pose_mode"] = record.PoseMode
			}
			_ = json.NewEncoder(w).Encode(result)
			return
		}
		if path == "/api/camera-people" {
			var sighting struct {
				Camera    string       `json:"camera"`
				Source    string       `json:"source"`
				Positions [][]*float64 `json:"positions"`
			}
			if json.Unmarshal(body, &sighting) != nil || sighting.Source == "" || sighting.Camera == "" || sighting.Positions == nil || len(sighting.Positions) > 6 {
				fail(502, "Invalid camera detections.")
				return
			}
			for _, point := range sighting.Positions {
				if len(point) != 3 || point[0] == nil || point[1] == nil || point[2] == nil {
					fail(502, "Invalid person position.")
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": record.Status, "frame": frame, "room_sha256": digest, "camera": sighting.Camera, "source": sighting.Source,
				"captured_at": record.Captured, "expires_at": record.Expires, "positions": sighting.Positions,
			})
			return
		}
		var live map[string]json.RawMessage
		if err := json.Unmarshal(body, &live); err != nil {
			fail(502, "Invalid localization response.")
			return
		}
		// Older workers include offline evaluations in their viewer payloads.
		delete(live, "go2_replay")
		delete(live, "robot_pose")
		delete(live, "held_out")
		_ = json.NewEncoder(w).Encode(live)
	}
}
