package twin

import (
	"bytes"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

// Replay the proposals and identity verdicts from the Nov 29 Go2 frame.
// The placeholder JPEG lets the ordinary find endpoint run without a camera or model.
func TestCameraProposalsCannotOverwriteRoomMemory(t *testing.T) {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewGray(image.Rect(0, 0, 1280, 720)), nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query, proposals, descriptions, verdict string
		seen                                    bool
	}{
		{"pink bike", `{"objects":[{"box":[4,222,582,997]}]}`, `{"descriptions":["pink plastic toy with white polka dots"]}`, `{"matches":[false]}`, false},
		{"trash bin", `{"objects":[{"box":[302,58,877,910]},{"box":[717,324,999,999]}]}`, `{"descriptions":["black couch","light blue exercise ball"]}`, `{"matches":[false,false]}`, false},
		{"christmas tree", `{"objects":[{"box":[150,0,390,490]}]}`, `{"descriptions":["Christmas tree with red and white ornaments"]}`, `{"matches":[true]}`, true},
	} {
		t.Run(tc.query, func(t *testing.T) {
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			room := saveLocalizeTestRoom(t, store, "Office", true)
			roomFrame := room.Site.ID + "/" + room.Site.ModelRevision
			prior := RoomObject{X: 7, Z: 1, SeenUnix: 100}
			if err := store.SaveObject(roomFrame, tc.query, prior); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			target := twinrobot.ObjectTarget{Frame: roomFrame, X: 2, Z: -1, CapturedAt: now}
			robot := &objectEvidenceTestRobot{target: target}
			session := &robotSession{robot: robot}
			server := Server{Store: store, observers: map[string]*robotSession{"go2": session}}
			client := &http.Client{Transport: findRoundTrip(func(r *http.Request) (*http.Response, error) {
				var body string
				switch r.URL.Path {
				case "/api/tags":
					body = `{"models":[{"name":"replay"}]}`
				case "/api/show":
					body = `{"capabilities":["vision"]}`
				case "/api/chat":
					var req struct{ Format struct{ Required []string } }
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Format.Required) != 1 {
						t.Fatalf("invalid inference request: %+v, %v", req, err)
					}
					var answer string
					switch req.Format.Required[0] {
					case "objects":
						answer = tc.proposals
					case "descriptions":
						answer = tc.descriptions
					case "matches":
						answer = tc.verdict
					default:
						t.Fatalf("unexpected inference stage %v", req.Format.Required)
					}
					raw, err := json.Marshal(map[string]any{"done": true, "message": map[string]string{"content": answer}})
					if err != nil {
						t.Fatal(err)
					}
					body = string(raw)
				default:
					t.Fatalf("unexpected endpoint %s", r.URL)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			request, err := json.Marshal(robotFindRequest{Serial: "go2", Query: tc.query, Model: "replay", Image: frame.Bytes(), Received: now.UnixNano(), CameraMode: "go2-front-native-1280x720"})
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			server.robotFindObjectUsing(w, httptest.NewRequest(http.MethodPost, "/v1/robot/find-object", bytes.NewReader(request)), client)
			var result robotFindResponse
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusOK {
				t.Fatalf("find returned %d: %s", w.Code, w.Body)
			}
			if result.Seen != tc.seen || result.Navigable != tc.seen || (result.EvidenceID != "") != tc.seen || (result.Target != nil) != tc.seen || len(result.Boxes) != 0 {
				t.Fatalf("unexpected finding: %+v", result)
			}
			saved, err := store.Frame(roomFrame)
			if err != nil {
				t.Fatal(err)
			}
			want := prior
			if tc.seen {
				want = RoomObject{X: target.X, Z: target.Z, SeenUnix: now.Unix(), SeenNanos: now.Nanosecond()}
			}
			if got := saved.Objects[tc.query]; got != want {
				t.Fatalf("saved sighting %+v, want %+v", got, want)
			}
		})
	}
}
