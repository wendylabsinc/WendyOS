package twin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"github.com/wendylabsinc/wendy/go/internal/twinvision"
)

// Use the same HTTP client and sequence translation as the Apple bridge.
func TestViewerRoomLocalization(t *testing.T) {
	for _, scenario := range []string{"lidar", "verified camera", "camera misses", "excluded references", "no frame", "stop during match", "superseded upload"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, frame := cameraTestServer(t)
			server := httptest.NewServer(s.Handler())
			defer server.Close()
			robot := &searchRobot{ready: true, matchAfter: -1}
			robot.fusionHook = func() (twinrobot.SiteFusionReport, error) {
				report := twinrobot.SiteFusionReport{}
				if scenario == "lidar" || robot.visuals[len(robot.visuals)-1] != nil {
					report.Candidates = []twinrobot.SiteRobotCandidate{{X: 2}}
					report.Tracking.Fits = []sitenav.RegistrationFit{{Valid: true}}
				}
				return report, nil
			}
			session := &robotSession{robot: robot, serial: "test"}
			s.robots["operator"] = session
			client := twinrobot.Remote{Handle: "operator", URL: server.URL + "/", Client: server.Client()}
			call := func(q twinrobot.Request) twinrobot.Response {
				t.Helper()
				result, err := client.Call(q)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			command := twinrobot.Request{Operation: "match-room", Sequence: 1, Frame: strings.ToUpper(frame), CameraAvailable: true}
			if scenario == "lidar" {
				command.Operation = "search-room"
				command.ChairGeometryAvailable = true
				// The desktop can refresh a legacy room without a new room scan.
				emptyMask := []int{}
				if err := s.Store.saveRoomGeometry(localizationGeometryFixture(frame), &emptyMask); err != nil {
					t.Fatal(err)
				}
			}
			if !call(command).NeedsGeometry {
				t.Fatal("missing mesh was not requested")
			}
			mesh := localizationGeometryFixture(command.Frame)
			if command.ChairGeometryAvailable {
				mesh.Chairs = []sitenav.ChairVolume{}
			}
			command.Fusion, _ = json.Marshal(mesh)
			mask := []int{}
			if scenario == "excluded references" {
				mask = []int{0}
			}
			command.ExcludedLandmarks = &mask
			stop := twinrobot.Request{Operation: "stop", Sequence: 2}
			if scenario == "superseded upload" {
				call(stop)
				if _, err := client.Call(command); err == nil {
					t.Fatal("upload restarted a stopped request")
				}
				return
			}

			var fits int
			solver := s.cameraSolver
			s.cameraSolver = func(ctx context.Context, lm []byte, f twinvision.Frame, lens [9]float64, p int32, verify bool) (twinvision.Result, error) {
				if p != 1 || lens[0] != 500 || f.Width != 32 || verify != (fits == 1) {
					t.Errorf("unexpected solve: %v, provenance %d, verify %t", lens, p, verify)
				}
				fits++
				if scenario == "camera misses" {
					return twinvision.Result{}, errors.New("no camera match")
				}
				return solver(ctx, lm, f, lens, p, verify)
			}
			if call(command).NeedsGeometry {
				t.Fatal("contributed mesh was ignored")
			}
			poll := twinrobot.Request{Operation: "search-poll", MatchSequence: 1}
			deadline := time.Now().Add(6 * time.Second)
			var demands int
			for {
				if time.Now().After(deadline) {
					t.Fatal("localization did not finish")
				}
				status := call(poll)
				if status.CameraDemand != 0 {
					demands++
					view := twinrobot.Request{Operation: "room-camera-frame", MatchSequence: 1, View: status.CameraDemand}
					if scenario == "stop during match" {
						call(stop)
						// The outstanding match must end without another fusion or motion.
						break
					}
					if scenario == "verified camera" || scenario == "camera misses" {
						view.CameraSample = &twinrobot.RoomCameraSample{Frame: cameraFrame(uint64(demands)), MeasuredLens: []float64{500, 500, 16, 16, 0, 0, 0, 0, 0}}
					}
					call(view)
					if _, err := client.Call(view); err == nil {
						t.Fatal("accepted duplicate frame")
					}
				}
				if status.SearchState == "complete" {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if scenario == "stop during match" {
				for call(poll).SearchState == "searching" {
					if time.Now().After(deadline) {
						t.Fatal("search continued after stop")
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if robot.turns != 0 || robot.moves != 0 || robot.discoveryAttempts != 0 {
				t.Fatal("stationary match issued motion")
			}
			switch scenario {
			case "lidar":
				if demands != 0 || fits != 0 || !session.pending.RequestConfirmation || session.pendingSequence != desktopSequenceStride+1 {
					t.Fatal("LiDAR result did not skip camera and retain confirmation sequence")
				}
			case "excluded references":
				if fits != 0 || demands != 0 {
					t.Fatal("tried to match using excluded room landmarks")
				}
			case "camera misses":
				if fits != 1 || demands != 1 || session.pendingSequence != 0 {
					t.Fatal("failed camera solve supplied a visual hint")
				}
			case "verified camera":
				if demands != 2 || fits != 2 || len(robot.visuals) != 2 || robot.visuals[1] == nil || session.pendingRoot != desktopSequenceStride {
					t.Fatalf("camera pair did not reach fusion: demands %d fits %d hints %v", demands, fits, robot.visuals)
				}
			default:
				if demands != 1 || fits != 0 || session.pendingSequence != 0 {
					t.Fatal("used missing or canceled camera evidence")
				}
			}
			// A later match uses the same persisted geometry without a mesh payload.
			r := call(twinrobot.Request{Operation: "match-room", Sequence: 3, Frame: command.Frame})
			if r.NeedsGeometry {
				t.Fatal("requested existing geometry")
			}
			for call(twinrobot.Request{Operation: "search-poll", MatchSequence: 3}).SearchState == "searching" {
				if time.Now().After(deadline) {
					t.Fatal("second match did not finish")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

type viewerRoomRobot struct {
	*searchRobot
	winner, confirmed string
	frames            chan []string
}

func (r *viewerRoomRobot) ConfirmLocalization(_, _ uint64, frame string, _ int) error {
	r.confirmed = frame
	return nil
}

func (r *viewerRoomRobot) Status() twinrobot.SiteRobotSnapshot {
	state := r.searchRobot.Status()
	state.Frame, state.Aligned = r.confirmed, r.confirmed != ""
	return state
}

func (r *viewerRoomRobot) FuseLocalization(_ uint64, input twinrobot.SiteFusionRequest) (twinrobot.SiteFusionReport, error) {
	frames := input.Frames()
	r.frames <- frames
	frame := input.Frame
	if input.ContainsFrame(r.winner) {
		frame = r.winner
	}
	return twinrobot.SiteFusionReport{
		Frame: frame, Candidates: []twinrobot.SiteRobotCandidate{{X: 2}},
		Tracking: sitenav.TrackingResult{Fits: []sitenav.RegistrationFit{{Valid: true}}},
	}, nil
}

func TestViewerSearchIncludesOtherSavedRoom(t *testing.T) {
	s, _, frame := cameraTestServer(t)
	if err := s.Store.SaveLocalizationGeometry(localizationGeometryFixture(frame)); err != nil {
		t.Fatal(err)
	}
	other := saveLocalizeTestRoom(t, s.Store, "Office", true)
	saveLocalizeTestRoom(t, s.Store, "Unmapped", false)
	otherFrame := other.Site.ID + "/" + other.Site.ModelRevision
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	robot := &viewerRoomRobot{searchRobot: &searchRobot{ready: true}, frames: make(chan []string, 1), winner: otherFrame}
	s.robots["operator"] = &robotSession{robot: robot, serial: "test"}
	client := twinrobot.Remote{Handle: "operator", URL: server.URL + "/", Client: server.Client()}
	for i, all := range []bool{false, true} {
		seq := uint64(i + 1)
		_, err := client.Call(twinrobot.Request{Operation: "search-room", Frame: frame, ConfirmedFrameAvailable: all, Sequence: seq})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{frame}
		if all {
			want = append(want, otherFrame)
		}
		select {
		case frames := <-robot.frames:
			slices.Sort(want)
			slices.Sort(frames)
			if !slices.Equal(frames, want) {
				t.Fatalf("matching %v, want %v", frames, want)
			}
		case <-time.After(time.Second * 3):
			t.Fatal("search did not match")
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			result, err := client.Call(twinrobot.Request{Operation: "search-poll", MatchSequence: seq})
			if err != nil {
				t.Fatal(err)
			}
			if result.SearchState == "complete" {
				var report twinrobot.SiteFusionReport
				if err := json.Unmarshal(result.Fusion, &report); err != nil {
					t.Fatal(err)
				}
				if all && (report.ConfirmedFrame != otherFrame || report.RequestConfirmation || len(report.Candidates) != 0) || !all && (!report.RequestConfirmation || report.Frame != frame || report.ConfirmedFrame != "") {
					t.Fatalf("unexpected confirmation for %q", report.Frame)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("search did not finish")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func TestRoomCameraLensSelection(t *testing.T) {
	sample := twinrobot.RoomCameraSample{Frame: twinvision.Frame{Width: 1280, Height: 720, Codec: "H.264"}}
	lens, provenance, err := roomCameraLens(&sample)
	if err != nil || provenance != 2 || lens != go2PresetLens {
		t.Fatal("Go2 native preset must stay assumed")
	}
	sample.Frame.Width = 640
	if _, p, err := roomCameraLens(&sample); p != 0 || err != nil {
		t.Fatal("preset applied to another capture mode")
	}
	sample.MeasuredLens = []float64{700, 700, 320, 240, 0, 0, 0, 0, 0}
	if k, p, err := roomCameraLens(&sample); p != 1 || k[0] != 700 || err != nil {
		t.Fatal("valid measurement lost")
	}
	sample.MeasuredLens[0] = -1
	if _, _, err := roomCameraLens(&sample); err == nil {
		t.Fatal("invalid measurement replaced with an estimate")
	}
}

func TestNativeGo2LensSharedAcrossSearches(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	latest := twinrobot.NativeGo2Lens{MeasuredAt: 2, Values: go2PresetLens}
	latest.Values[0] = 800
	stale := twinrobot.NativeGo2Lens{MeasuredAt: 1, Values: go2PresetLens}
	for _, upload := range []*twinrobot.NativeGo2Lens{&latest, &stale, nil} {
		lens, source, err := store.nativeGo2Lens("dog", upload)
		if err != nil || lens != latest.Values || source != 1 {
			t.Fatalf("measured calibration: %v, %d, %v", lens, source, err)
		}
	}
	lens, source, err := store.nativeGo2Lens("other", nil)
	if err != nil || source != 2 || lens != go2PresetLens {
		t.Fatal("preset lost for another robot")
	}
	latest.Values[0] = -1
	if _, _, err := store.nativeGo2Lens("dog", &latest); err == nil {
		t.Fatal("accepted invalid intrinsics")
	}
}
