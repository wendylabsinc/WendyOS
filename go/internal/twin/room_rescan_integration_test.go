package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func TestRetireGo2FrameCancelsSearchWithoutAnExistingAlignment(t *testing.T) {
	first, endFirst := context.WithCancel(t.Context())
	defer endFirst()
	second, endSecond := context.WithCancel(t.Context())
	defer endSecond()
	s := &Server{observers: map[string]*robotSession{
		"searching": {robot: &setupTestRobot{}, searchFrames: []string{"another/frame", "ROOM/OLD"}, searchCancel: endFirst},
		"other":     {robot: &setupTestRobot{}, searchFrames: []string{"another/frame"}, searchCancel: endSecond},
	}}
	s.retireGo2Frame("room/old")
	if first.Err() == nil || second.Err() != nil {
		t.Fatal("only the search using the retired geometry should be canceled")
	}
}

func TestRescanKeepsPeopleAndMovementInTheirOriginalFrame(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	original, err := store.Put(room())
	if err != nil {
		t.Fatal(err)
	}
	id := original.Site.ID
	oldFrame := id + "/" + original.Site.ModelRevision
	robot := &setupTestRobot{state: twinrobot.SiteRobotSnapshot{
		Frame: oldFrame, Pose: true, Aligned: true, MeasurementsReady: true,
	}}
	g1ctx, cancelG1 := context.WithCancel(t.Context())
	defer cancelG1()
	s := &Server{Store: store, G1: &G1Controller{active: &g1Run{
		status: robotTaskStatus{Frame: oldFrame, State: "running"}, cancel: cancelG1,
	}}}
	httpAPI := s.Handler()
	s.observers["go2"] = &robotSession{serial: "go2", robot: robot}
	request := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		httpAPI.ServeHTTP(w, httptest.NewRequest(method, "/v1/rooms/"+id+path, bytes.NewReader(data)))
		return w
	}
	people := func(revision string, observations ...PersonObservation) *httptest.ResponseRecorder {
		return request(http.MethodPost, "/people", map[string]any{"modelRevision": revision, "observations": observations})
	}
	observation := PersonObservation{Camera: uuid.NewString(), Position: Point{X: 2}, ObservedAt: float64(time.Now().UnixMilli()) / 1000}
	if w := people(original.Site.ModelRevision, observation); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "observedAt") {
		t.Fatalf("people in original frame: %d %s", w.Code, w.Body)
	}

	replacement := original
	replacement.Site.ModelRevision = uuid.NewString()
	replacement.Model = []byte("PK\x03\x04replacement")
	if w := request(http.MethodPut, "/frames/"+replacement.Site.ModelRevision, replacement); w.Code/100 != 2 {
		t.Fatalf("rescan: %d %s", w.Code, w.Body)
	}
	if g1ctx.Err() == nil {
		t.Fatal("rescan kept a G1 order alive in the retired frame")
	}
	newG1, cancelNewG1 := context.WithCancel(t.Context())
	defer cancelNewG1()
	s.G1.active = &g1Run{status: robotTaskStatus{Frame: id + "/" + replacement.Site.ModelRevision, State: "running"}, cancel: cancelNewG1}
	if w := request(http.MethodPut, "/frames/"+replacement.Site.ModelRevision, replacement); w.Code/100 != 2 || newG1.Err() != nil {
		t.Fatalf("rescan retry interrupted the replacement frame: %d %s", w.Code, w.Body)
	}
	if w := people(replacement.Site.ModelRevision); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("people from original scan in replacement frame: %d %s", w.Code, w.Body)
	}
	if w := people(original.Site.ModelRevision, observation); w.Code/100 == 2 {
		t.Fatalf("accepted a retired frame as a live observation: %s", w.Body)
	}
	status := setupCommandCall(s, t.Context(), nil, robotCommandRequest{Action: "status", Serial: "go2"})
	var reply struct {
		Snapshot twinrobot.SiteRobotSnapshot
	}
	if err := json.Unmarshal(status.Body.Bytes(), &reply); err != nil || status.Code != 200 || reply.Snapshot.Aligned || reply.Snapshot.Frame != "" {
		t.Fatalf("status still reports the retired frame: %d %s", status.Code, status.Body)
	}
	x, z := 1.0, 0.0
	command := robotCommandRequest{Action: "go_to", Serial: "go2", RequestID: "previous-scan", RoomFrame: oldFrame, XMeters: &x, ZMeters: &z}
	w := setupCommandCall(s, t.Context(), nil, command)
	var result twinrobot.CommandResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.State != "rejected" || len(robot.recorded()) != 0 {
		t.Fatalf("command in retired frame: %d %s", w.Code, w.Body)
	}
}
