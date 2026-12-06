package twin

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func TestSurveyRecallUsesLatestCompletedSurveyInRoomRevision(t *testing.T) {
	directory := t.TempDir()
	store, err := NewStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	a := saveLocalizeTestRoom(t, store, "Office", false)
	b := saveLocalizeTestRoom(t, store, "Kitchen", false)
	frame := a.Site.ID + "/" + a.Site.ModelRevision
	robot := &setupTestRobot{state: twinrobot.SiteRobotSnapshot{Aligned: true, Frame: frame}}
	session := &robotSession{robot: robot}
	server := &Server{Store: store, observers: map[string]*robotSession{"go2": session}}
	when := time.Unix(100, 0).UTC()
	survey := chairsurvey.Result{Query: "blue chairs", Frame: frame, SeenAt: when, Visible: 2, Resolved: true, Positions: []chairsurvey.Point{{X: 2}, {Z: -2}}}
	server.rememberSurvey(survey)
	server.Store, err = NewStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	lookup := func() *chairsurvey.Result {
		t.Helper()
		w := setupCommandCall(server, t.Context(), nil, robotCommandRequest{Action: "status", Query: "blue chair", Serial: "go2"})
		var data struct {
			Last *chairsurvey.Result `json:"last_survey"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil {
			t.Fatal(w.Body.String())
		}
		return data.Last
	}
	if got := lookup(); got == nil || len(got.Positions) != 2 || got.Positions[1].Z != -2 {
		t.Fatalf("persisted positions: %+v", got)
	}
	robot.state.Frame = b.Site.ID + "/" + b.Site.ModelRevision
	if got := lookup(); got != nil {
		t.Fatal("recalled a survey in the wrong room", got)
	}
	robot.state.Frame = frame
	newer := survey
	newer.Resolved, newer.Visible, newer.Positions, newer.SeenAt = false, 1, nil, when.Add(time.Hour)
	server.rememberSurvey(newer)
	server.rememberSurvey(survey)
	if got := lookup(); got == nil || got.Resolved || got.Visible != 1 || !got.SeenAt.Equal(newer.SeenAt) {
		t.Fatalf("out-of-order or uncertain newer survey lost: %+v", got)
	}
}
