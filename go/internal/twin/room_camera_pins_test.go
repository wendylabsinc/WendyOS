package twin

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRoomCameraPinsReadOnly(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saved := room()
	saved.Model = []byte("PK\x03\x04model")
	saved, err = store.Put(saved)
	if err != nil {
		t.Fatal(err)
	}
	now := float64(time.Now().Unix())
	id, rev := saved.Site.ID, saved.Site.ModelRevision
	digest := fmt.Sprintf("%x", sha256.Sum256(saved.Model))
	key := strings.Repeat("x", 32)
	token := filepath.Join(t.TempDir(), "token")
	if err = os.WriteFile(token, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	cam := "80cd0f2c-2437-4ceb-8c37-10806d882e61"
	var batch map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/camera-pins/"+id || r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("wrong upstream request")
		}
		json.NewEncoder(w).Encode(batch)
	}))
	defer upstream.Close()
	s := Server{Store: store}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/rooms/{id}/camera-pins", func(w http.ResponseWriter, r *http.Request) { s.serveRoomCameraPins(w, r, upstream.URL, token) })
	for _, tc := range []struct {
		name         string
		status, pins int
	}{{"valid", 200, 1}, {"expired", 200, 0}, {"future", 200, 0}, {"wrong-scan", 409, 0}, {"missing-frame", 502, 0}, {"missing-position", 502, 0}, {"simulated", 502, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			source := map[string]any{"camera_id": cam, "frame_id": cam + ":1", "authenticated": true, "proposal_id": "o0", "sha256": strings.Repeat("c", 64), "transport": "authenticated-lan", "proposal_origin": "detector"}
			pos := map[string]any{"frame": "site", "site_id": id, "model_revision": rev, "x_m": 1.5, "y_m": 0.0}
			pin := map[string]any{"object_id": "1b798eb2-3b4e-4290-9c58-ac32baed73c9", "calibration_id": strings.Repeat("a", 64), "label": "chair", "uncertainty_m": .2, "source": source, "map_position": pos, "last_seen": now - 2, "last_seen_basis": "gateway_receive_time", "expires_at": now + 28}
			batch = map[string]any{"schema": "wendy.room-camera-pins.v1", "site_id": id, "model_revision": rev, "model_sha256": digest, "pins": []any{pin}}
			switch tc.name {
			case "expired":
				pin["expires_at"] = now - 1
			case "future":
				pin["last_seen"] = now + 5
			case "wrong-scan":
				batch["model_sha256"] = strings.Repeat("f", 64)
			case "missing-frame":
				source["frame_id"] = ""
			case "missing-position":
				delete(pos, "x_m")
			case "simulated":
				source["authenticated"] = false
			}
			out := httptest.NewRecorder()
			mux.ServeHTTP(out, httptest.NewRequest("GET", "/v1/rooms/"+id+"/camera-pins", nil))
			if out.Code != tc.status {
				t.Fatalf("status %d: %s", out.Code, out.Body.String())
			}
			if tc.status == 200 {
				var result roomCameraPins
				if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil || len(result.Pins) != tc.pins {
					t.Fatal(result, err)
				}
			}
		})
	}
	current, err := store.State(id)
	if err != nil || current.Revision != saved.Revision || len(current.Objects) != 0 || len(current.Waypoints) != 0 {
		t.Fatal("read changed room", err)
	}
}
