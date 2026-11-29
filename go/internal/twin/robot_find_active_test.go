package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/shared/chairsurvey"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

type objectSearchTestOwner struct {
	target                 twinrobot.ObjectTarget
	recallFrame            string
	recallX, recallZ       float64
	recallBlocked          bool
	mu                     sync.Mutex
	state                  twinrobot.SiteRobotSnapshot
	moves, turns, retreats int
	backtrackChecks        int
	backtrackFault         error
	allowBacktrack         bool
	closed                 bool
	fault                  error
	stepFault              error
	lookFault              error
	placePosition          twinrobot.CameraPlacePosition
	rejectView             bool
	abortStep              bool
	staleScan              bool
}

func (o *objectSearchTestOwner) Status() twinrobot.SiteRobotSnapshot {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.staleScan {
		o.state.ScanReceivedUnixNanos = time.Now().UnixNano()
	}
	return o.state
}
func (o *objectSearchTestOwner) Check() error { o.mu.Lock(); defer o.mu.Unlock(); return o.fault }
func (o *objectSearchTestOwner) Close()       { o.mu.Lock(); defer o.mu.Unlock(); o.closed = true }
func (o *objectSearchTestOwner) Look(_ uint64, direction int) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fault != nil {
		return o.fault
	}
	if o.lookFault != nil {
		return o.lookFault
	}
	o.turns++
	o.state.LookState = 2
	o.state.LookDirection = 1
	return nil
}
func (o *objectSearchTestOwner) ObjectSearchBacktrack(uint64) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.backtrackChecks++
	if o.backtrackFault != nil {
		return o.backtrackFault
	}
	if !o.allowBacktrack {
		return errors.New("rear path unavailable")
	}
	o.retreats++
	o.lookFault = nil
	o.state.DiscoveryState = 2
	return nil
}
func (o *objectSearchTestOwner) DiscoveryStepToward(logical uint64, frame string, x, z float64) error {
	o.mu.Lock()
	o.recallFrame, o.recallX, o.recallZ = frame, x, z
	blocked := o.recallBlocked
	o.mu.Unlock()
	if blocked {
		return twinrobot.ErrDiscoveryBlocked
	}
	return o.DiscoveryStep(logical)
}
func (o *objectSearchTestOwner) DiscoveryStep(uint64) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fault != nil {
		return o.fault
	}
	if o.stepFault != nil {
		return o.stepFault
	}
	o.moves++
	o.state.DiscoveryState = 2
	if o.abortStep {
		o.state.DiscoveryState = 3
		o.state.LastMotionFailure = "Discovery stopped: measured obstacle overlaps route."
	}
	return nil
}
func (o *objectSearchTestOwner) SearchCameraView(received int64, after time.Time) (*twinrobot.SearchCameraView, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fault != nil {
		return nil, o.fault
	}
	if o.rejectView || !time.Unix(0, received).After(after) {
		return nil, errors.New("stale or unmatched view")
	}
	return &twinrobot.SearchCameraView{}, nil
}
func (o *objectSearchTestOwner) CheckSearchCameraView(*twinrobot.SearchCameraView) error {
	return o.Check()
}

func (o *objectSearchTestOwner) MeasureSurveyView(view *twinrobot.SearchCameraView, boxes [][4]float64) (chairsurvey.View, error) {
	return chairsurvey.View{SeenAt: time.Now(), Positions: make([]*chairsurvey.Point, len(boxes))}, o.CheckSearchCameraView(view)
}

func (o *objectSearchTestOwner) FinishSearchCameraView(view *twinrobot.SearchCameraView, _ [4]float64) (twinrobot.ObjectTarget, error) {
	if err := o.CheckSearchCameraView(view); err != nil {
		return twinrobot.ObjectTarget{}, err
	}
	o.Close()
	return o.target, nil
}

func (o *objectSearchTestOwner) PlaceInSearchView(*twinrobot.SearchCameraView) (twinrobot.CameraPlacePosition, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.placePosition, o.placePosition.Frame != ""
}

type objectSearchTestVision struct {
	place         string
	mu            sync.Mutex
	calls, seenAt int
	counts        []int
	started       chan struct{}
	release       chan struct{}
}

func (v *objectSearchTestVision) recognizePlace(context.Context, []byte) (string, error) {
	return v.place, nil
}

func (v *objectSearchTestVision) locate(ctx context.Context, _ []byte, _ string) ([4]float64, bool, error) {
	v.mu.Lock()
	v.calls++
	number := v.calls
	started, release := v.started, v.release
	v.started = nil
	v.mu.Unlock()
	if started != nil {
		close(started)
	}
	if release != nil {
		<-release
	} // Deliberately return a late success even after cancellation.
	if number <= len(v.counts) {
		if n := v.counts[number-1]; n > 1 {
			return [4]float64{}, false, make(multipleObjectMatches, n)
		}
		return [4]float64{.1, .2, .3, .4}, v.counts[number-1] == 1, nil
	}
	return [4]float64{.1, .2, .3, .4}, v.seenAt > 0 && number >= v.seenAt, nil
}
func activeObjectFixture(t *testing.T, vision *objectSearchTestVision) (*Server, *robotSession, *activeObjectJob, *objectSearchTestOwner) {
	t.Helper()
	return activeObjectFixtureAction(t, vision, "find_active")
}
func activeObjectFixtureAction(t *testing.T, vision *objectSearchTestVision, action string) (*Server, *robotSession, *activeObjectJob, *objectSearchTestOwner) {
	t.Helper()
	life, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	robot := &setupTestRobot{state: twinrobot.SiteRobotSnapshot{MeasurementsReady: true}}
	session := &robotSession{robot: robot, serial: "go2", commandReceipts: map[string]robotCommandReceipt{}}
	server := &Server{Context: life, observers: map[string]*robotSession{"go2": session}}
	owner := &objectSearchTestOwner{state: twinrobot.SiteRobotSnapshot{MeasurementsReady: true}}
	request := robotCommandRequest{Serial: "go2", Action: action, RequestID: "find-this-object", Query: "blue chair"}
	requestCtx, requestDone := context.WithCancel(context.Background())
	initial, launch := server.prepareActiveObjectSearchUsing(requestCtx, session, request, vision, func(context.Context, robotControl) (activeObjectOwner, error) { return owner, nil })
	if launch == nil || initial.State != "running" {
		t.Fatal(initial)
	}
	session.commandReceipts[request.RequestID] = robotCommandReceipt{request: request, result: initial}
	session.activeObjectMu.Lock()
	job := session.activeObject
	session.activeObjectMu.Unlock()
	t.Cleanup(job.cancel)
	launch()
	requestDone() // Normal HTTP completion must not cancel the search.
	return server, session, job, owner
}

var objectTestJPEG struct {
	sync.Once
	data []byte
}

func activeObjectJPEG() []byte {
	objectTestJPEG.Do(func() {
		var out bytes.Buffer
		_ = jpeg.Encode(&out, image.NewRGBA(image.Rect(0, 0, 1280, 720)), nil)
		objectTestJPEG.data = out.Bytes()
	})
	return objectTestJPEG.data
}
func submitObjectTestView(server *Server, job *activeObjectJob, token string, received int64) *httptest.ResponseRecorder {
	data, _ := json.Marshal(activeObjectViewRequest{Serial: "go2", RequestID: job.request.RequestID, ViewID: token, Image: activeObjectJPEG(), Received: received, CameraMode: "go2-front-native-1280x720"})
	w := httptest.NewRecorder()
	server.activeObjectView(w, httptest.NewRequest(http.MethodPost, "/v1/robot/find-view", bytes.NewReader(data)))
	return w
}
func awaitObjectResult(t *testing.T, server *Server, job *activeObjectJob, feed bool) twinrobot.CommandResult {
	t.Helper()
	deadline := time.After(25 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		job.mu.Lock()
		result := job.result
		job.mu.Unlock()
		if result.State != "running" {
			return result
		}
		if feed && result.ObjectSearch != nil && result.ObjectSearch.ViewID != "" {
			// A captured frame arrives after its demand, including under synctest's
			// virtual clock where both goroutines may otherwise share an instant.
			time.Sleep(time.Nanosecond)
			w := submitObjectTestView(server, job, result.ObjectSearch.ViewID, time.Now().UnixNano())
			if w.Code != 200 {
				t.Fatal(w.Body.String())
			}
		}
		select {
		case <-deadline:
			t.Fatal("object search did not finish")
		case <-tick.C:
		}
	}
}
func awaitObjectToken(t *testing.T, job *activeObjectJob) string {
	t.Helper()
	var token string
	waitSetupCondition(t, func() bool { job.mu.Lock(); defer job.mu.Unlock(); token = job.progress.ViewID; return token != "" })
	return token
}
func TestRoomCountUsesStationaryViewsAndStopsOnRejectedTurn(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprintf("blocked=%t", blocked), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				counts := []int{0, 1, 2, 2, 1, 0}
				server, _, job, owner := activeObjectFixtureAction(t, &objectSearchTestVision{counts: counts}, "count_active")
				wantTurns, wantState := 5, "completed"
				if blocked {
					owner.mu.Lock()
					owner.lookFault = errors.New("turn blocked by measured obstacle")
					owner.mu.Unlock()
					counts, wantTurns, wantState = counts[:1], 0, "failed"
				}
				result := awaitObjectResult(t, server, job, true)
				owner.mu.Lock()
				defer owner.mu.Unlock()
				if result.State != wantState || result.ObjectSearch == nil || !slices.Equal(result.ObjectSearch.Counts, counts) ||
					result.ObjectSearch.Turns != wantTurns || owner.turns != wantTurns || owner.moves != 0 || owner.backtrackChecks != 0 || !owner.closed {
					t.Fatalf("result=%+v counts=%+v turns=%d moves=%d", result, result.ObjectSearch, owner.turns, owner.moves)
				}
			})
		})
	}
}

func TestActiveObjectSearchFindsAfterMeasuredViewpointWithoutRoom(t *testing.T) {
	vision := &objectSearchTestVision{seenAt: 2}
	server, _, job, owner := activeObjectFixture(t, vision)
	// Retrying the same identity must return the receipt before model setup.
	retry := setupCommandCall(server, context.Background(), nil, job.request)
	if retry.Code != 200 {
		t.Fatal(retry.Body.String())
	}
	result := awaitObjectResult(t, server, job, true)
	retry = setupCommandCall(server, context.Background(), nil, job.request)
	if retry.Code != 200 || !strings.Contains(retry.Body.String(), `"state":"completed"`) {
		t.Fatal(retry.Body.String())
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if result.State != "completed" || !result.ObjectSearch.Seen || result.ObjectSearch.Navigable || result.Snapshot.Aligned || result.Snapshot.Frame != "" || owner.moves != 1 || owner.turns != 0 || !owner.closed {
		t.Fatalf("unexpected search result %+v owner%+v", result, owner)
	}
}
func TestActiveSearchUpdatesMovedObjectWithoutApproach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		room := saveLocalizeTestRoom(t, store, "Office", true)
		frame := room.Site.ID + "/" + room.Site.ModelRevision
		if err := store.SaveObject(frame, "blue chair", RoomObject{X: 10, Z: 4, SeenUnix: time.Now().Unix() - 60}); err != nil {
			t.Fatal(err)
		}
		state := twinrobot.SiteRobotSnapshot{MeasurementsReady: true, Pose: true, Aligned: true, Frame: frame}
		owner := &objectSearchTestOwner{state: state, target: twinrobot.ObjectTarget{Frame: frame, X: 2, Z: -1, CapturedAt: time.Now()}}
		session := &robotSession{robot: &setupTestRobot{state: state}, serial: "go2"}
		s := &Server{Store: store, Context: t.Context(), observers: map[string]*robotSession{"go2": session}}
		owner.placePosition = twinrobot.CameraPlacePosition{Frame: frame, X: 0.1, Z: 0.2, Captured: time.Now()}
		q := robotCommandRequest{Action: "find_active", Serial: "go2", Query: "the Blue Chair", RequestID: "updated-location"}
		initial, launch := s.prepareActiveObjectSearchUsing(t.Context(), session, q, &objectSearchTestVision{seenAt: 1, place: "garden"}, func(context.Context, robotControl) (activeObjectOwner, error) {
			return owner, nil
		})
		if initial.State != "running" || launch == nil {
			t.Fatal(initial)
		}
		launch()
		result := awaitObjectResult(t, s, session.activeObject, true)
		if result.State != "completed" || !result.ObjectSearch.Seen || result.ObjectSearch.Navigable || owner.turns != 0 || owner.moves != 0 {
			t.Fatalf("unexpected search outcome: %+v", result)
		}
		synctest.Wait()
		saved, err := store.Frame(frame)
		if err != nil {
			t.Fatal(err)
		}
		if views := saved.RecognizedPlaces["garden"]; len(views) != 1 || views[0].X != owner.placePosition.X || views[0].Z != owner.placePosition.Z {
			t.Fatalf("missing garden viewpoint: %+v", views)
		}
		got := saved.Objects["blue chair"]
		if got.X != 2 || got.Z != -1 || got.SeenUnix != owner.target.CapturedAt.Unix() {
			t.Fatalf("stale room sighting: %+v", got)
		}
	})
}

func TestActiveObjectSearchStopsAtMovementAndTurnLimits(t *testing.T) {
	server, _, job, owner := activeObjectFixture(t, &objectSearchTestVision{})
	result := awaitObjectResult(t, server, job, true)
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if result.State != "failed" || result.ObjectSearch.Seen || owner.moves != 3 || owner.turns != 6 || !owner.closed {
		t.Fatalf("unbounded search: %s moves%d turns%d", result.Message, owner.moves, owner.turns)
	}
}

func TestSearchBlockedReasons(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, _, job, owner := activeObjectFixture(t, &objectSearchTestVision{})
		owner.mu.Lock()
		owner.stepFault = fmt.Errorf("%w: missing floor ahead", twinrobot.ErrDiscoveryBlocked)
		owner.lookFault = fmt.Errorf("%w: blocked turning footprint", twinrobot.ErrDiscoveryBlocked)
		owner.mu.Unlock()
		result := awaitObjectResult(t, server, job, true)
		owner.mu.Lock()
		defer owner.mu.Unlock()
		if result.State != "failed" || owner.moves != 0 || owner.turns != 0 || !owner.closed {
			t.Fatalf("blocked search moved or failed to close: %+v", result)
		}
		for _, reason := range []string{"missing floor ahead", "blocked turning footprint"} {
			if !strings.Contains(result.Message, reason) {
				t.Fatalf("lost preflight reason %q: %s", reason, result.Message)
			}
		}
	})
}

func TestActiveObjectSearchRecoversBlockedTranslationWithSafeTurn(t *testing.T) {
	server, _, job, owner := activeObjectFixture(t, &objectSearchTestVision{seenAt: 2})
	owner.mu.Lock()
	owner.abortStep = true
	owner.state.MotionRecoveryAllowed = true
	owner.mu.Unlock()
	started := time.Now()
	result := awaitObjectResult(t, server, job, true)
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if result.State != "completed" || owner.moves != 1 || owner.turns != 1 || result.ObjectSearch.Viewpoints != 1 || result.ObjectSearch.Turns != 1 || time.Since(started) < 2*time.Second {
		t.Fatalf("blocked move recovery incorrect: result=%+v moves=%d turns=%d", result, owner.moves, owner.turns)
	}
}

func TestActiveObjectSearchDoesNotRecoverUnacknowledgedStop(t *testing.T) {
	server, _, job, owner := activeObjectFixture(t, &objectSearchTestVision{})
	owner.mu.Lock()
	owner.abortStep = true
	owner.mu.Unlock()
	result := awaitObjectResult(t, server, job, true)
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if result.State != "failed" || owner.moves != 1 || owner.turns != 0 || !owner.closed {
		t.Fatal("unsafe recovery after unacknowledged stop", result)
	}
}

func TestActiveObjectSearchRecoveryRetainsAllMotionBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, _, job, owner := activeObjectFixture(t, &objectSearchTestVision{})
		owner.mu.Lock()
		owner.abortStep = true
		owner.state.MotionRecoveryAllowed = true
		owner.mu.Unlock()
		result := awaitObjectResult(t, server, job, true)
		owner.mu.Lock()
		defer owner.mu.Unlock()
		if result.State != "failed" || owner.moves != 3 || owner.turns != 6 || result.ObjectSearch.Viewpoints != 1 || !owner.closed {
			t.Fatalf("recovery reset the search budget: moves=%d turns=%d result=%+v", owner.moves, owner.turns, result)
		}
	})
}

func TestObjectSearchRecoveryRejectsLostControlAndStaleScans(t *testing.T) {
	for _, mode := range []string{"stale", "revoked", "superseded", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner := &objectSearchTestOwner{staleScan: mode == "stale", state: twinrobot.SiteRobotSnapshot{MeasurementsReady: true, MotionRecoveryAllowed: true}}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				time.AfterFunc(500*time.Millisecond, func() {
					owner.mu.Lock()
					defer owner.mu.Unlock()
					switch mode {
					case "revoked":
						owner.state.MotionRecoveryAllowed = false
					case "superseded":
						owner.fault = twinrobot.ErrLocalizationSearchSuperseded
					case "canceled":
						cancel()
					}
				})
				if err := waitObjectSearchRecovery(ctx, owner, owner.Status()); err == nil {
					t.Fatal("invalid recovery accepted")
				}
			})
		})
	}
}
func TestActiveObjectSearchRejectsStaleForeignAndDuplicateFrames(t *testing.T) {
	vision := &objectSearchTestVision{seenAt: 1, started: make(chan struct{}), release: make(chan struct{})}
	started := vision.started
	server, _, job, _ := activeObjectFixture(t, vision)
	token := awaitObjectToken(t, job)
	if w := submitObjectTestView(server, job, "wrong-token", time.Now().UnixNano()); w.Code == 200 {
		t.Fatal("accepted foreign view")
	}
	if w := submitObjectTestView(server, job, token, time.Now().Add(-time.Minute).UnixNano()); w.Code == 200 {
		t.Fatal("accepted stale view")
	}
	if w := submitObjectTestView(server, job, token, time.Now().UnixNano()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	<-started
	w := submitObjectTestView(server, job, token, time.Now().UnixNano())
	if w.Code != 200 || strings.Contains(w.Body.String(), `"view_id"`) {
		t.Fatal("accepted token remained demanded", w.Body.String())
	}
	close(vision.release)
	result := awaitObjectResult(t, server, job, false)
	vision.mu.Lock()
	defer vision.mu.Unlock()
	if result.State != "completed" || vision.calls != 1 {
		t.Fatal("duplicate frame reran inference", result, vision.calls)
	}
}
func TestActiveObjectSearchDiscardsLateVisionAfterStopOrSupersession(t *testing.T) {
	for _, superseded := range []bool{false, true} {
		t.Run(map[bool]string{false: "stop", true: "superseded"}[superseded], func(t *testing.T) {
			vision := &objectSearchTestVision{seenAt: 1, started: make(chan struct{}), release: make(chan struct{})}
			started := vision.started
			server, _, job, owner := activeObjectFixture(t, vision)
			token := awaitObjectToken(t, job)
			if w := submitObjectTestView(server, job, token, time.Now().UnixNano()); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			<-started
			want := "canceled"
			if superseded {
				owner.mu.Lock()
				owner.fault = twinrobot.ErrLocalizationSearchSuperseded
				owner.mu.Unlock()
				want = "superseded"
			} else {
				w := setupCommandCall(server, context.Background(), nil, robotCommandRequest{Action: "stop", Serial: "go2", RequestID: "stop-search-now"})
				if w.Code != 200 {
					t.Fatal(w.Body.String())
				}
			}
			close(vision.release)
			result := awaitObjectResult(t, server, job, false)
			owner.mu.Lock()
			defer owner.mu.Unlock()
			if result.State != want || result.ObjectSearch.Seen || owner.moves+owner.turns != 0 || !owner.closed {
				t.Fatal("late vision escaped cancellation", result)
			}
		})
	}
}

func TestActiveObjectSearchRejectsOldViewAfterNewJob(t *testing.T) {
	server, session, job, _ := activeObjectFixture(t, &objectSearchTestVision{})
	token := awaitObjectToken(t, job)
	replacement := &activeObjectJob{request: robotCommandRequest{RequestID: "different-search"}, frames: make(chan activeObjectFrame, 1)}
	session.activeObjectMu.Lock()
	session.activeObject = replacement
	session.activeObjectMu.Unlock()
	w := submitObjectTestView(server, job, token, time.Now().UnixNano())
	if w.Code == 200 || len(replacement.frames) != 0 {
		t.Fatal("old camera token entered replacement search")
	}
	job.cancel()
	result := awaitObjectResult(t, server, job, false)
	if result.State != "canceled" {
		t.Fatal(result)
	}
}

func TestActiveObjectSearchBacktracksThenLooks(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprint("partial=", partial), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, _, job, owner := activeObjectFixture(t, &objectSearchTestVision{seenAt: 3})
				owner.mu.Lock()
				owner.allowBacktrack = true
				owner.lookFault = twinrobot.ErrDiscoveryBlocked
				if partial {
					owner.abortStep, owner.state.MotionRecoveryAllowed = true, true
				} else {
					owner.stepFault = twinrobot.ErrDiscoveryBlocked
				}
				owner.mu.Unlock()
				result := awaitObjectResult(t, server, job, true)
				owner.mu.Lock()
				defer owner.mu.Unlock()
				if result.State != "completed" || owner.retreats != 1 || owner.turns != 1 || result.ObjectSearch.Viewpoints != 1 || !owner.closed {
					t.Fatalf("backtrack did not lead to a new view: %+v", result)
				}
			})
		})
	}
}
