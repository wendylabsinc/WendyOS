package twin

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func TestRecognizedPlacePersistsInOriginalFrame(t *testing.T) {
	dir := t.TempDir()
	store, _ := NewStore(dir)
	room := saveLocalizeTestRoom(t, store, "Home", false)
	frame := room.Site.ID + "/" + room.Site.ModelRevision
	kitchen := RoomObject{X: 2, Z: 3, SeenUnix: 10}
	if err := store.SaveRecognizedPlace(frame, "kitchen", kitchen); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveRecognizedPlace(frame, "kitchen", RoomObject{X: 3, Z: 3, SeenUnix: 20}); err != nil {
		t.Fatal(err)
	}
	current, err := store.Frame(frame)
	if err != nil || current.Revision != room.Revision+1 || len(current.RecognizedPlaces["kitchen"]) != 1 {
		t.Fatalf("repeated observation changed saved place: %+v, %v", current, err)
	}
	current.RecognizedPlaces["kitchen"][0].X = 999
	current.RecognizedPlaces = nil // A client edits metadata without sending place labels.
	if _, err := store.Put(current); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	current, err = reopened.Frame(frame)
	if got := current.RecognizedPlaces["kitchen"]; err != nil || len(got) != 1 || got[0] != kitchen {
		t.Fatalf("saved place lost: %+v, %v", got, err)
	}
	if err := store.SaveRecognizedPlace(room.Site.ID+"/another-frame", "kitchen", kitchen); err == nil {
		t.Fatal("recorded place in stale map")
	}
	if err := store.SaveRecognizedPlace(frame, "walk forward", kitchen); err == nil {
		t.Fatal("recorded arbitrary model output")
	}
	if err := store.SaveRecognizedPlace(frame, "bedroom", RoomObject{X: math.NaN(), SeenUnix: 30}); err == nil {
		t.Fatal("recorded nonfinite pose")
	}
}

func TestRecognizedPlaceNavigationAndExplicitNamePrecedence(t *testing.T) {
	store, _ := NewStore(t.TempDir())
	room := saveLocalizeTestRoom(t, store, "Home", false)
	frame := room.Site.ID + "/" + room.Site.ModelRevision
	first := RoomObject{X: 1, Z: 2, SeenUnix: 10}
	other := RoomObject{X: 5, Z: 2, SeenUnix: 20}
	robot := &commandRobot{state: twinrobot.SiteRobotSnapshot{Frame: frame, MeasurementsReady: true, Pose: true, Aligned: true, X: 8}}
	s := &Server{Store: store, observers: map[string]*robotSession{"go2": {robot: robot, serial: "go2"}}}
	run := func(action, id, name string) twinrobot.CommandResult {
		t.Helper()
		w := setupCommandCall(s, context.Background(), nil, robotCommandRequest{Serial: "go2", Action: action, RequestID: id, Destination: name})
		var result twinrobot.CommandResult
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 {
			t.Fatalf("unexpected command response: %d %s", w.Code, w.Body.String())
		}
		return result
	}
	if err := store.SaveRecognizedPlace(frame, "bedroom", first); err != nil {
		t.Fatal(err)
	}
	if result := run("go_to", "first-goal", "Bedroom"); result.State != "completed" || len(robot.commands) != 1 || robot.commands[0].X != first.X || !robot.commands[0].MeasuredFloor {
		t.Fatal(result, robot.commands)
	}
	if err := store.SaveRecognizedPlace(frame, "bedroom", other); err != nil {
		t.Fatal(err)
	}
	if result := run("go_to", "ambiguous-goal", "Bedroom"); result.State != "rejected" || !strings.Contains(result.Message, "numbered") || len(robot.commands) != 1 {
		t.Fatal(result, robot.commands)
	}
	w := setupCommandCall(s, context.Background(), nil, robotCommandRequest{Serial: "go2", Action: "status"})
	var status struct {
		Recognized map[string]RoomObject `json:"recognized_places"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil || status.Recognized["bedroom 1"] != first || status.Recognized["bedroom 2"] != other {
		t.Fatal(w.Body.String())
	}
	if result := run("go_to", "second-goal", "bedroom 2"); result.State != "completed" || len(robot.commands) != 2 || robot.commands[1].X != other.X || !robot.commands[1].MeasuredFloor {
		t.Fatal(result, robot.commands)
	}
	if result := run("remember", "own-bedroom", "Bedroom"); result.State != "completed" {
		t.Fatal(result)
	}
	if result := run("go_to", "named-bedroom", "bedroom"); result.State != "completed" || len(robot.commands) != 3 || robot.commands[2].X != 8 || robot.commands[2].MeasuredFloor {
		t.Fatal(result, robot.commands)
	}
}
