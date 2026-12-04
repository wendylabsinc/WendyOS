package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/places"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func TestParsePlaceRequiresTwoDistinctCuesAndSupportedLabel(t *testing.T) {
	for _, reply := range []string{
		`{"place":{"label":"command","cues":["one","two"]}}`,
		`{"place":{"label":"bedroom","cues":["BED"," bed "]}}`,
		`{"place":{"label":"bedroom","cues":[]}}`,
		`{"place":"kitchen"}`,
		`{"objects":[]}`,
	} {
		if got := parsePlace(reply); got != "" {
			t.Errorf("labeled %s as %q", reply, got)
		}
	}
	for _, label := range places.Labels() {
		data, _ := json.Marshal(map[string]any{"place": map[string]any{"label": label, "cues": []string{"visible cue one", "visible cue two"}}})
		if got := parsePlace(string(data)); got != label {
			t.Errorf("got %q, want %q", got, label)
		}
	}
}

func TestSnapshotPlaceClassifiesGroundedViewOnly(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	room := saveLocalizeTestRoom(t, store, "test", true)
	frame := room.Site.ID + "/" + room.Site.ModelRevision
	robot := &objectEvidenceTestRobot{placePosition: twinrobot.CameraPlacePosition{Frame: frame, X: 1.25, Z: 2, Captured: time.Now()}}
	s := &Server{Store: store, observers: map[string]*robotSession{"robot": {robot: robot}}}
	data, _ := json.Marshal(placeSnapshot{Serial: "robot", Image: activeObjectJPEG(), Received: time.Now().UnixNano()})
	answer := `{"place":{"label":"living room","cues":["couch","coffee table"]}}`
	chats := 0
	client := &http.Client{Transport: findRoundTrip(func(r *http.Request) (*http.Response, error) {
		text := `{"models":[{"name":"vision"}]}`
		switch r.URL.Path {
		case "/api/show":
			text = `{"capabilities":["vision"]}`
		case "/api/chat":
			chats++
			var req struct {
				Format   struct{ Properties map[string]json.RawMessage }
				Messages []struct{ Images [][]byte }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Format.Properties["objects"] != nil || req.Format.Properties["place"] == nil || len(req.Messages) != 1 || !bytes.Equal(req.Messages[0].Images[0], activeObjectJPEG()) {
				t.Fatal("wrong scene inference", err)
			}
			raw, _ := json.Marshal(map[string]any{"done": true, "message": map[string]string{"content": answer}})
			text = string(raw)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(text))}, nil
	})}
	for _, mode := range []string{"no pose", "pose lost after inference", "valid"} {
		switch mode {
		case "no pose":
			robot.geometryErr = context.Canceled
		case "pose lost after inference":
			robot.geometryErr = nil
			robot.placePosition.Frame = ""
		case "valid":
			robot.placePosition.Frame = frame
		}
		w := httptest.NewRecorder()
		s.robotSnapshotPlaceUsing(w, httptest.NewRequest("POST", "/v1/robot/snapshot-place", bytes.NewReader(data)), client)
		saved, err := store.Frame(frame)
		if err != nil || w.Code != http.StatusNoContent {
			t.Fatal(mode, err, w.Code)
		}
		places := saved.RecognizedPlaces["living room"]
		if mode == "valid" {
			if len(places) != 1 || places[0].X != 1.25 || places[0].Z != 2 || places[0].SeenUnix != robot.placePosition.Captured.Unix() {
				t.Fatal(places)
			}
		} else if len(places) != 0 {
			t.Fatal(mode, places)
		}
	}
	if chats != 2 || len(robot.commands) != 0 {
		t.Fatal(chats, robot.commands)
	}
}

func TestSnapshotLabelYieldsToSearch(t *testing.T) {
	var priority visionPriority
	ctx, finish, ok := priority.trySnapshot(t.Context())
	if !ok {
		t.Fatal("snapshot skipped on idle gateway")
	}
	if _, _, ok := priority.trySnapshot(t.Context()); ok {
		t.Fatal("concurrent labels admitted")
	}
	endSearch := priority.startSearch()
	if ctx.Err() == nil {
		t.Fatal("search did not preempt snapshot")
	}
	finish()
	if _, _, ok := priority.trySnapshot(t.Context()); ok {
		t.Fatal("snapshot admitted during search")
	}
	endSearch()
	if _, finish, ok := priority.trySnapshot(t.Context()); !ok {
		t.Fatal("did not release search")
	} else {
		finish()
	}
}

func TestObjectMissCanLabelPlaceWithoutDelayingCameraResult(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	room := saveLocalizeTestRoom(t, store, "test", true)
	frame := room.Site.ID + "/" + room.Site.ModelRevision
	p := twinrobot.CameraPlacePosition{Frame: frame, X: 3, Z: -2, Captured: time.Now()}
	robot := &objectEvidenceTestRobot{placePosition: p}
	s := &Server{Context: t.Context(), Store: store, observers: map[string]*robotSession{"robot": {robot: robot}}}
	started := make(chan struct{})
	release := make(chan struct{})
	client := &http.Client{Transport: findRoundTrip(func(r *http.Request) (*http.Response, error) {
		text := `{"models":[{"name":"vision"}]}`
		switch r.URL.Path {
		case "/api/show":
			text = `{"capabilities":["vision"]}`
		case "/api/chat":
			var req struct {
				Format   struct{ Properties map[string]json.RawMessage }
				Messages []struct{ Images [][]byte }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 1 || len(req.Messages[0].Images) != 1 || !bytes.Equal(req.Messages[0].Images[0], activeObjectJPEG()) {
				return nil, errors.New("wrong camera frame or request")
			}
			answer := `{"objects":[]}`
			if req.Format.Properties["place"] != nil {
				if req.Format.Properties["objects"] != nil {
					return nil, errors.New("combined inference changes object grounding")
				}
				close(started)
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-release:
				}
				answer = `{"place":{"label":"bedroom","cues":["bed","nightstands"]}}`
			}
			raw, _ := json.Marshal(map[string]any{"done": true, "message": map[string]string{"content": answer}})
			text = string(raw)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(text))}, nil
	})}
	raw, _ := json.Marshal(robotFindRequest{CameraMode: "go2-front-native-1280x720", Serial: "robot", Query: "backpack", Image: activeObjectJPEG(), Received: p.Captured.UnixNano()})
	w := httptest.NewRecorder()
	s.robotFindObjectUsing(w, httptest.NewRequest(http.MethodPost, "/v1/robot/find-object", bytes.NewReader(raw)), client)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("aligned camera miss did not request a label")
	}
	close(release)
	var response robotFindResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Seen || response.Navigable || len(robot.commands) != 0 {
		t.Fatal(w.Body.String())
	}
	waitSetupCondition(t, func() bool {
		saved, err := store.Frame(frame)
		if err != nil {
			t.Fatal(err)
		}
		places := saved.RecognizedPlaces["bedroom"]
		return len(places) == 1 && places[0].X == p.X && places[0].Z == p.Z && len(saved.Objects) == 0
	})
}
