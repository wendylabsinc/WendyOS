package twin

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func TestControllerHistoryRestart(t *testing.T) {
	dir := t.TempDir()
	server := func() *Server {
		store, err := NewStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		return &Server{Store: store, Context: t.Context()}
	}
	first := server()
	robot := &setupTestRobot{state: twinrobot.SiteRobotSnapshot{MeasurementsReady: true}}
	open := func(context.Context, string) (robotControl, error) { return robot, nil }
	q := robotCommandRequest{Action: "turn", Serial: "go2", Degrees: 45, RequestID: "test-command"}
	original := setupCommandCall(first, t.Context(), open, q)
	if original.Code != 200 || len(robot.recorded()) != 1 {
		t.Fatal(original.Body)
	}

	// Start from only the volume with no live robot available.
	next := server()
	for _, action := range []string{"receipt", "turn"} {
		retry := q
		retry.Action = action
		reply := setupCommandCall(next, t.Context(), nil, retry)
		if reply.Code != 200 || reply.Body.String() != original.Body.String() {
			t.Fatalf("%s after restart: %s", action, reply.Body)
		}
	}
	q.Degrees++
	if reply := setupCommandCall(next, t.Context(), nil, q); reply.Code != 400 {
		t.Fatal("accepted conflicting request after restart", reply.Body)
	}

	// A crash after reservation but before (or during) execution has the
	// same disk state. Neither a lookup nor a submitted retry can replay it.
	q.RequestID = "interrupted-command"
	if prior, err := first.Store.savedCommand(q, true); prior != nil || err != nil {
		t.Fatal(prior, err)
	}
	for _, action := range []string{"turn", "receipt"} {
		retry := q
		retry.Action = action
		w := setupCommandCall(next, t.Context(), open, retry)
		var result twinrobot.CommandResult
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.State != "unknown" || w.Code != 200 {
			t.Fatal(w.Body, err)
		}
	}
	if len(robot.recorded()) != 1 || len(next.observers) != 0 {
		t.Fatal("recovery opened the robot or dispatched another command")
	}
}

func TestControllerHistoryReservationRace(t *testing.T) {
	dir := t.TempDir()
	q := robotCommandRequest{Action: "remember", Destination: "Lab", RequestID: "one-identity", Serial: "go2"}
	claimed := make(chan bool, 2)
	for range 2 {
		store, err := NewStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			record, err := store.savedCommand(q, true)
			if err != nil {
				t.Error(err)
			}
			claimed <- err == nil && record == nil
		}()
	}
	if <-claimed == <-claimed {
		t.Fatal("expected exactly one reservation")
	}
}

func TestControllerHistoryWriteFailureBlocksDispatchAndAllowsStop(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "controller-history.db"), 0700); err != nil {
		t.Fatal(err)
	}
	robot := &setupTestRobot{state: twinrobot.SiteRobotSnapshot{MeasurementsReady: true}}
	s := &Server{Store: store, observers: map[string]*robotSession{"go2": {robot: robot}}}
	q := robotCommandRequest{Action: "turn", Degrees: 45, Serial: "go2", RequestID: "storage-failure"}
	if w := setupCommandCall(s, t.Context(), nil, q); w.Code != 500 || len(robot.recorded()) != 0 {
		t.Fatal(w.Body)
	}
	q.Action = "stop"
	if w := setupCommandCall(s, t.Context(), nil, q); w.Code != 200 || len(robot.recorded()) != 1 || robot.recorded()[0].Action != "stop" {
		t.Fatal(w.Body)
	}
}

func TestLocalizationCheckpointRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: store}
	old := &localizationDiagnostics{RequestID: "older", State: "running"}
	recent := &localizationDiagnostics{RequestID: "newer", State: "running"}
	s.checkpointLocalization("go2", old, true)
	s.checkpointLocalization("go2", recent, true)
	recent.Headings = []headingDiagnostics{{Attempts: 3}}
	s.checkpointLocalization("go2", recent, false)
	old.State = "completed"
	s.checkpointLocalization("go2", old, false)
	read := func(want string) {
		t.Helper()
		reopened, err := NewStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		handler := (&Server{Store: reopened}).Handler()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "/v1/robot/localization-diagnostics?serial=go2", nil))
		var got localizationDiagnostics
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.State != want || got.RequestID != "newer" || len(got.Headings) != 1 || got.Headings[0].Attempts != 3 {
			t.Fatal(w.Body, err)
		}
	}
	read("unknown")
	recent.State = "completed"
	s.checkpointLocalization("go2", recent, false)
	read("completed")
}

func TestBackgroundLocalizationCommitsOutcomeWithDiagnostics(t *testing.T) {
	s, session, _, q, factory := activeFixture(t)
	if w := activeCommandCall(s, t.Context(), factory, q); w.Code != 200 {
		t.Fatal(w.Body)
	}
	waitSetupCondition(t, func() bool { return activeReceipt(session, q.RequestID).State == "completed" })
	next, err := NewStore(s.Store.directory)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := next.savedCommand(q, false)
	if err != nil || receipt == nil || receipt.Result.State != "completed" {
		t.Fatal(receipt, err)
	}
	record, err := next.savedLocalization(q.Serial)
	if err != nil || record == nil || record.RequestID != q.RequestID || record.State != receipt.Result.State {
		t.Fatal(record, err)
	}
}
