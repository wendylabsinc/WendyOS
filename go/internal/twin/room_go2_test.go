package twin

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

func TestRoomGo2RequiresFreshScanFrame(t *testing.T) {
	now := time.Unix(100, 0)
	age := 150.0
	stale := 751.0
	const frame = "room/model"
	valid := twinrobot.SiteRobotSnapshot{Frame: frame, Aligned: true, IdleMeasurementsReady: true, PoseCaptureAgeMS: &age, PoseReceivedAgeMS: &age, ScanAgeMS: &age, X: 2.5, Z: 3, Yaw: -1.6}
	for _, trial := range []struct {
		name     string
		alter    func(*twinrobot.SiteRobotSnapshot)
		accepted bool
	}{
		{"measured", func(s *twinrobot.SiteRobotSnapshot) {}, true},
		{"raw odometry", func(s *twinrobot.SiteRobotSnapshot) { s.Aligned = false }, false},
		{"coarse clock", func(s *twinrobot.SiteRobotSnapshot) { s.TimingUnavailable = true }, false},
		{"arrival time", func(s *twinrobot.SiteRobotSnapshot) { s.UsingArrivalTiming = true }, false},
		{"old scan", func(s *twinrobot.SiteRobotSnapshot) { s.ScanAgeMS = &stale }, false},
		{"missing capture time", func(s *twinrobot.SiteRobotSnapshot) { s.PoseCaptureAgeMS = nil }, false},
		{"another scan", func(s *twinrobot.SiteRobotSnapshot) { s.Frame = "other/model" }, false},
		{"invalid location", func(s *twinrobot.SiteRobotSnapshot) { s.X = math.NaN() }, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			state := valid
			trial.alter(&state)
			out := roomGo2Reading{Status: "observing", Lidar: true, Odometry: true, Expires: 104}
			out.mapPose(state, frame, "digest", now)
			if (out.Pose != nil) != trial.accepted {
				t.Fatal(out)
			}
			if trial.accepted && (out.Pose.X != 2.5 || out.Pose.Y != -3 || out.Pose.Heading != -1.6 || out.Digest != "digest" || out.Method != "lidar_odometry" || math.Abs(out.Expires-100.6) > 1e-8) {
				t.Fatal(out)
			}
		})
	}
}

func TestRoomGo2Disconnected(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saved := room()
	saved.Model = []byte("PK\x03\x04model")
	if _, err = st.Put(saved); err != nil {
		t.Fatal(err)
	}
	handler := (&Server{Store: st}).Handler()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/rooms/"+saved.Site.ID+"/go2", nil))
	var out roomGo2Reading
	if err = json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || out.Source != "physical" || out.Status != "unavailable" || out.Pose != nil || out.Camera || out.Lidar || out.Odometry {
		t.Fatal(out)
	}
}

func TestRoomGo2UnpairedUsesCanonicalRoomIdentity(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saved := room()
	saved.Site.ID = strings.ToUpper(saved.Site.ID)
	saved.Site.ModelRevision = strings.ToUpper(saved.Site.ModelRevision)
	saved.Model = []byte("PK\x03\x04model")
	if _, err := store.Put(saved); err != nil {
		t.Fatal(err)
	}
	server := Server{Store: store, Conn: previewRobotConn{scenario: "unpaired", t: t}}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/v1/rooms/"+strings.ToLower(saved.Site.ID)+"/go2", nil))
	var out roomGo2Reading
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	want := strings.ToLower(saved.Site.ID + "/" + saved.Site.ModelRevision)
	if out.Frame != want || out.Paired == nil || *out.Paired || out.LastKnown != nil {
		t.Fatal(out)
	}
}
