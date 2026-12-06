package twin

import (
	"bytes"
	"encoding/json"
	"errors"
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

type objectEvidenceTestRobot struct {
	commandRobot
	placePosition twinrobot.CameraPlacePosition
	geometryErr   error
	routeErr      error
	target        twinrobot.ObjectTarget
}

func (r *objectEvidenceTestRobot) BeginObjectView(int64, int, int) (*twinrobot.ObjectView, error) {
	return &twinrobot.ObjectView{}, r.geometryErr
}
func (r *objectEvidenceTestRobot) LocateObjectView(*twinrobot.ObjectView, [4]float64) (twinrobot.ObjectTarget, error) {
	return r.target, r.routeErr
}

func (r *objectEvidenceTestRobot) PlaceInObjectView(*twinrobot.ObjectView) (twinrobot.CameraPlacePosition, bool) {
	return r.placePosition, r.placePosition.Frame != ""
}

type findRoundTrip func(*http.Request) (*http.Response, error)

func (f findRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFindEndpointLocalCameraToEvidenceWithoutMotion(t *testing.T) {
	var jpegBytes bytes.Buffer
	jpeg.Encode(&jpegBytes, image.NewRGBA(image.Rect(0, 0, 1280, 720)), nil)
	for _, mode := range []string{"grounded", "blocked-route", "visible-only", "no-match", "unknown-mode", "model-error", "no-observer-seen", "no-observer-absent", "aligned-miss", "ambiguous-room-miss", "roomless-miss"} {
		t.Run(mode, func(t *testing.T) {
			robot := &objectEvidenceTestRobot{}
			if mode == "visible-only" {
				robot.geometryErr = errors.New("waiting for localization")
			}
			session := &robotSession{robot: robot}
			s := &Server{observers: map[string]*robotSession{"robot": session}}
			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s.Store = store
			room := saveLocalizeTestRoom(t, store, "Office", mode != "roomless-miss")
			frame := room.Site.ID + "/" + room.Site.ModelRevision
			robot.target = twinrobot.ObjectTarget{Frame: frame, X: 2, Z: -1, ApproachX: 1, Support: 3, CapturedAt: time.Now(), Calibration: "community-estimated"}
			if mode == "blocked-route" {
				robot.routeErr = errors.New("measured floor does not support an approach")
			}
			if mode == "ambiguous-room-miss" {
				saveLocalizeTestRoom(t, store, "Kitchen", true)
			}
			robot.state.Aligned = mode == "aligned-miss"
			noObserver := strings.HasPrefix(mode, "no-observer-")
			if noObserver {
				s.observers = nil
			}
			absent := mode == "no-match" || mode == "no-observer-absent" || strings.HasSuffix(mode, "-miss")
			calls := 0
			client := &http.Client{Transport: findRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Host != "127.0.0.1:11434" {
					t.Fatal("escaped local runtime")
				}
				text := `{"models":[{"name":"vision"}]}`
				switch r.URL.Path {
				case "/api/show":
					text = `{"capabilities":["vision"]}`
				case "/api/chat":
					var body struct {
						Messages []struct {
							Content string
							Images  [][]byte `json:"images"`
						} `json:"messages"`
					}
					json.NewDecoder(r.Body).Decode(&body)
					if len(body.Messages) != 1 {
						t.Fatal("wrong number of messages")
					}
					msg := body.Messages[0]
					content := `{"objects":[{"box":[100,100,500,800]}]}`
					if strings.Contains(msg.Content, "Compare each observed description") {
						if len(msg.Images) != 0 {
							t.Fatal("comparison received image")
						}
						content = `{"matches":[true]}`
					} else {
						if len(msg.Images) != 1 || !bytes.Equal(msg.Images[0], jpegBytes.Bytes()) {
							t.Fatal("wrong camera image")
						}
						if strings.Contains(msg.Content, "Identify the physical object") {
							if strings.Contains(strings.ToLower(msg.Content), "chair") {
								t.Fatal("verification leaked the requested label")
							}
							content = `{"descriptions":["blue chair with a back and legs"]}`
						} else if absent {
							content = `{"objects":[]}`
						}
					}
					output := map[string]any{"done": true, "message": map[string]string{"content": content}}
					if mode == "model-error" {
						output["error"] = "failed"
					}
					raw, _ := json.Marshal(output)
					text = string(raw)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(text))}, nil
			})}
			q := robotFindRequest{Serial: "robot", Query: "The  Blue Chair", Image: jpegBytes.Bytes(), Received: time.Now().UnixNano(), CameraMode: "go2-front-native-1280x720"}
			if mode == "unknown-mode" {
				q.CameraMode = ""
			}
			raw, _ := json.Marshal(q)
			w := httptest.NewRecorder()
			s.robotFindObjectUsing(w, httptest.NewRequest(http.MethodPost, "/v1/robot/find-object", bytes.NewReader(raw)), client)
			remembered, err := store.Frame(frame)
			if err != nil {
				t.Fatal(err)
			}
			ranged := mode == "grounded" || mode == "blocked-route"
			sighting, saved := remembered.Objects["blue chair"]
			if saved != ranged || saved && (sighting.X != 2 || sighting.Z != -1 || sighting.SeenUnix != robot.target.CapturedAt.Unix()) {
				t.Fatalf("incorrect saved sighting for %s: %+v", mode, remembered.Objects)
			}
			recall, err := store.recallObject("robot", "blue chair", "")
			if err != nil {
				t.Fatal(err)
			}
			visualOnly := !absent && mode != "model-error" && !ranged
			if (recall.CameraSeen != nil) != visualOnly || visualOnly && recall.CameraSeen.UnixNano() != q.Received {
				t.Fatalf("lost or invented visual sighting for %s: %+v", mode, recall)
			}
			if len(robot.commands) != 0 {
				t.Fatal("finding object moved robot")
			}
			if mode == "model-error" {
				if w.Code == 200 {
					t.Fatal("ignored runtime error")
				}
				return
			}
			if w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			var result robotFindResponse
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.Seen == absent || result.Navigable != (mode == "grounded") || (absent && calls != 3) || (!absent && calls != 5) {
				t.Fatalf("%+v calls%d", result, calls)
			}
			if result.LocalizationAvailable != (mode == "no-match" || mode == "no-observer-absent" || mode == "ambiguous-room-miss") {
				t.Fatalf("unexpected localization availability in %s: %+v", mode, result)
			}
			if mode == "grounded" {
				cmd, err := objectEvidenceCommand(session, result.EvidenceID)
				if err != nil || cmd.Action != "approach_object" || cmd.ObjectView == nil {
					t.Fatalf("%+v %v", cmd, err)
				}
			} else if result.EvidenceID != "" || result.Target != nil {
				t.Fatal("created unsafe evidence")
			}
			if noObserver {
				if len(s.observers) != 0 {
					t.Fatal("visual finding created an observer")
				}
				if !absent && !strings.Contains(result.Message, "no geometric controller") {
					t.Fatal(result.Message)
				}
			}
		})
	}
}
