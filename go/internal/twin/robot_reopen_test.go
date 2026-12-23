package twin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

type reopenRobot struct {
	robotControl
	state    twinrobot.SiteRobotSnapshot
	lastStop uint64
	releases int
}

func (r *reopenRobot) Status() twinrobot.SiteRobotSnapshot   { return r.state }
func (r *reopenRobot) Snapshot() twinrobot.SiteRobotSnapshot { return r.state }
func (r *reopenRobot) Stop(sequence uint64)                  { r.lastStop = sequence }
func (r *reopenRobot) ReleaseOperator()                      { r.releases++ }
func (r *reopenRobot) ResumeOperator(_ string, lastReserved uint64) (uint64, error) {
	return lastReserved + 1, nil
}

func TestMapReopensWithLiveRoomPoseAndNewHandle(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tracked, err := store.Put(room())
	if err != nil {
		t.Fatal(err)
	}
	frame := tracked.Site.ID + "/" + tracked.Site.ModelRevision
	s := &Server{Store: store}
	s.initialize()
	robot := &reopenRobot{state: twinrobot.SiteRobotSnapshot{Frame: frame, Pose: true, Aligned: true, X: 2, Z: 3, Yaw: .4}}
	s.observers["go2"] = &robotSession{robot: robot, serial: "go2"}
	call := func(q twinrobot.Request, status int) twinrobot.Response {
		t.Helper()
		b, err := json.Marshal(robotSessionAction{Request: q, PreserveRoomAlignment: true})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/robot", bytes.NewReader(b))
		s.robotSessionAction(w, req)
		if w.Code != status {
			t.Fatalf("%s: %d %s", q.Operation, w.Code, w.Body.String())
		}
		var result twinrobot.Response
		if status == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	call(twinrobot.Request{Operation: "open", Serial: "go2", Frame: "other/revision"}, 400)
	open := twinrobot.Request{Operation: "open", Serial: "go2", Frame: strings.ToUpper(frame)}
	first := call(open, 200).Handle
	call(open, 409)
	call(twinrobot.Request{Operation: "stop", Handle: first, Sequence: 10}, 200)
	last := robot.lastStop
	// An in-flight request may still be waiting on a camera or model. Closing
	// must release control immediately; only the next open needs to drain it.
	session := s.observers["go2"]
	body, err := json.Marshal(twinrobot.Request{Operation: "close", Handle: first})
	if err != nil {
		t.Fatal(err)
	}
	session.operatorMu.RLock()
	w := httptest.NewRecorder()
	released := make(chan struct{})
	go func() {
		defer close(released)
		s.robotSessionAction(w, httptest.NewRequest(http.MethodPost, "/v1/robot", bytes.NewReader(body)))
	}()
	select {
	case <-released:
		session.operatorMu.RUnlock()
	case <-time.After(time.Second):
		session.operatorMu.RUnlock()
		<-released
		t.Fatal("close waited for an outstanding request before releasing control")
	}
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	second := call(open, 200).Handle
	state := call(twinrobot.Request{Operation: "poll", Handle: second}, 200).Snapshot
	if first == "" || first == second || !state.Aligned || state.Frame != robot.state.Frame || state.X != 2 || state.Z != 3 || state.Yaw != .4 || robot.lastStop != last {
		t.Fatal("reopen lost live pose or issued a command", state)
	}
	call(twinrobot.Request{Operation: "close", Handle: first}, 400)
	call(twinrobot.Request{Operation: "stop", Handle: first, Sequence: 11}, 400)
	if robot.releases != 1 || robot.lastStop != last {
		t.Fatal("revoked handle affected current operator")
	}
	call(twinrobot.Request{Operation: "stop", Handle: second, Sequence: 1}, 200)
	if robot.lastStop <= last+desktopSequenceStride-1 {
		t.Fatal("new sequence overlaps the previous order", robot.lastStop)
	}
}
