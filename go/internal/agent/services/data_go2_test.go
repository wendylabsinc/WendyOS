package services

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/inference"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const go2PresenceYAML = `version: 1
name: go2-front-people
go2_live_only: true
sources:
  - camera: "unitree:GO2TEST1:front"
    capture: {store: detections}
inference:
  task: object-detection
  backend: yolo_onnx
  model: webnn/yolo11n
  model_file: onnx/yolo11n.onnx
  revision: 9c5acfdd74aaff2d0f47c51b878506361039a51f
  accelerator: auto
  labels: [person]
  threshold: 0.5
  rate: 2
  event: person_detected
  clear_after: 5s
  cooldown: 30s
capture:
  buffer: 0s
  after_trigger: 1s
  triggers: [{event: person_detected}]
upload: {when: manual}
export: {annotation: cvat}
`

func TestGo2PresenceRequiresAnExplicitLocalOnlyPlan(t *testing.T) {
	if _, err := data.ParseDocument([]byte(go2PresenceYAML)); err != nil {
		t.Fatal("CLI document validation rejected the plan", err)
	}
	c, err := data.ParseCampaign([]byte(go2PresenceYAML))
	if err != nil || c.Go2Serial() != "GO2TEST1" {
		t.Fatal(c, err)
	}
	if _, _, matched := c.Match(data.ApplicationRecord{Type: "event", Name: "person_detected"}); matched {
		t.Fatal("live-only plan matched a recording trigger")
	}
	for _, invalid := range [][2]string{
		{"go2_live_only: true", ""},
		{"go2_live_only: true", "go2_live_only: true\ngo2_binding: {}"},
		{"unitree:GO2TEST1:front", "*"},
		{"unitree:GO2TEST1:front", "v4l2:/dev/video0"},
		{"unitree:GO2TEST1:front", "unitree:GO2TEST1:back"},
		{"GO2TEST1", "*"}, {"GO2TEST1", ""}, {"GO2TEST1", "other:GO2TEST1"},
		{"store: detections", "store: video"},
		{"sources:", "sources:\n  - telemetry: true"},
		{"labels: [person]", "labels: [person, bike]"},
		{"when: manual", "when: always"},
		{"when: manual", "when: manual, destination: wendy"},
		{"buffer: 0s", "buffer: 5s"},
		{"triggers: [{event: person_detected}]", "mode: continuous"},
		{"version: 1", "version: 1\nnotify: {on: detection}"},
		{"version: 1", "version: 1\nfleet: robots"},
	} {
		plan := strings.Replace(go2PresenceYAML, invalid[0], invalid[1], 1)
		if _, err := data.ParseCampaign([]byte(plan)); err == nil {
			t.Errorf("accepted %q -> %q", invalid[0], invalid[1])
		}
	}
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.DeployCampaign([]byte(go2PresenceYAML)); err == nil {
		t.Fatal("deployed without the pairing service")
	}
}

func TestGo2PresenceReconnectNeedsSamePairingAndOwner(t *testing.T) {
	s, factory, normal, p, link := setupGo2Presence(t)
	session := deployGo2Presence(t, s, factory)
	p.opMu.Lock()
	s.inference.reconcileNow()
	p.opMu.Unlock()
	select {
	case <-session.closed:
		t.Fatal("reading pairings restarted the active detector")
	default:
	}
	if err := link.Close(); err != nil {
		t.Fatal(err)
	}
	s.inference.reconcileNow()
	receiveInference(t, session.closed)
	p.mu.Lock()
	pairedAt := p.sessions["GO2TEST1"].pairedAt
	newLink := &teleopFixtureLink{testUnitreeLink: newTestUnitreeLink(), messages: make(chan unitree.TopicMessage, 1), video: make(chan unitree.VideoFrame, 1)}
	p.sessions["GO2TEST1"].link = newLink
	p.sessions["GO2TEST1"].pairedAt = pairedAt.Add(time.Second)
	p.mu.Unlock()
	s.inference.reconcileNow()
	if s.inference.inferenceActive("go2-front-people") {
		t.Fatal("old campaign ran against a new pairing")
	}
	p.opMu.Lock()
	p.owner.OrgID = 43
	p.mu.Lock()
	p.sessions["GO2TEST1"].pairedAt = pairedAt
	p.mu.Unlock()
	p.opMu.Unlock()
	s.inference.reconcileNow()
	if s.inference.inferenceActive("go2-front-people") {
		t.Fatal("old campaign ran for another owner")
	}
	p.opMu.Lock()
	p.owner.OrgID = 42
	p.opMu.Unlock()
	s.inference.reconcileNow()
	restarted := receiveInference(t, factory.sessions)
	newLink.video <- unitree.VideoFrame{Received: time.Now(), AnnexB: []byte("synthetic")}
	if input := receiveInference(t, restarted.inputs); input.SourceID != "unitree:GO2TEST1:front" || input.FrameID == 0 {
		t.Fatal(input)
	}
	select {
	case <-normal.closed:
		t.Fatal("reconnect restarted the unrelated campaign")
	default:
	}
}

func TestGo2PresenceRejectsUnmatchedOrStaleFrames(t *testing.T) {
	now := time.Now()
	s := &DataService{}
	j := &campaignInferenceJob{owner: &campaignInferenceManager{service: s}, go2Frames: &go2FrameWindow{}, campaign: data.Campaign{
		Name: "go2", Go2LiveOnly: true, Inference: &data.CampaignInference{Labels: []string{"person"}},
	}}
	done := make(chan struct{})
	frame := &go2Frame{id: 10, done: done, posture: go2FramePosture{StandingStill: true}}
	j.go2Frames.slots[10] = frame
	r := inference.Result{FrameID: 10, SourceID: "unitree:GO2TEST1:front"}
	for _, received := range []time.Time{now.Add(time.Second), now.Add(-detectionRetention), {}} {
		frame.received = received
		j.publishGo2(r, nil, now)
	}
	frame.received = now
	r.FrameID += detectionCapacity
	j.publishGo2(r, nil, now)
	if len(s.detections.frames) != 0 {
		t.Fatal("stale or overwritten handle published")
	}
	r.FrameID = 10
	j.publishGo2(r, nil, now)
	j.publishGo2(r, nil, now)
	close(done)
	j.go2Frames.slots[11] = &go2Frame{id: 11, done: done, received: now}
	r.FrameID = 11
	j.publishGo2(r, nil, now)
	if len(s.detections.frames) != 1 || !s.detections.frames[0].Attributes.StandingStill {
		t.Fatal("duplicate or disconnected result published")
	}
}

func setupGo2Presence(t *testing.T) (*DataService, *inferenceTestFactory, *inferenceTestSession, *UnitreeService, *teleopFixtureLink) {
	t.Helper()
	pairing := testUnitreeService(t)
	link := &teleopFixtureLink{testUnitreeLink: newTestUnitreeLink(),
		messages: make(chan unitree.TopicMessage, 4), video: make(chan unitree.VideoFrame, 4)}
	pairing.sessions["GO2TEST1"] = &unitreeSession{link: link, pairedAt: time.Now().UTC(), cancel: func() {}, done: make(chan struct{})}
	s, factory, _, _ := newInferenceTestService(t, false)
	// A wildcard camera campaign is already armed. Neither of its streams
	// can be the paired WebRTC camera.
	normal := receiveInference(t, factory.sessions)
	for range 2 {
		input := receiveInference(t, normal.inputs)
		if strings.HasPrefix(input.SourceID, "unitree:") || input.FrameID != 0 {
			t.Fatal(input)
		}
		normal.results <- inference.Result{SourceID: input.SourceID, Generation: input.Generation, Type: "prediction"}
	}
	waitForCampaignState(t, "two fixed cameras", func() bool {
		rows, _, _, _ := s.detections.page("", true, time.Now())
		return len(rows) == 2
	})
	s.SetGo2Presence(pairing)
	return s, factory, normal, pairing, link
}

func deployGo2Presence(t *testing.T, s *DataService, f *inferenceTestFactory) *inferenceTestSession {
	t.Helper()
	resp, err := s.CampaignDeploy(unitreeTestContext(), &agentpbv2.DataCampaignDeployRequest{CampaignYaml: []byte(go2PresenceYAML)})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(resp.PlanJson, []byte("go2_binding")) || !bytes.Contains(resp.PlanJson, []byte("go2_live_only")) {
		t.Fatalf("unexpected public campaign plan: %s", resp.PlanJson)
	}
	return receiveInference(t, f.sessions)
}

func TestGo2PresenceOwnerAndPairedIdentity(t *testing.T) {
	s, factory, _, p, _ := setupGo2Presence(t)
	ctx := unitreeTestContext()
	foreign := unitreeTLSContext(t, "urn:wendy:org:43:user:fixture")
	for _, test := range []struct {
		ctx  context.Context
		plan string
		code codes.Code
	}{
		{context.Background(), go2PresenceYAML, codes.Unauthenticated},
		{foreign, go2PresenceYAML, codes.PermissionDenied},
		{ctx, strings.ReplaceAll(go2PresenceYAML, "GO2TEST1", "OTHER"), codes.FailedPrecondition},
		{ctx, strings.ReplaceAll(go2PresenceYAML, "go2-front-people", "people-all-cameras"), codes.InvalidArgument},
	} {
		if _, err := s.CampaignDeploy(test.ctx, &agentpbv2.DataCampaignDeployRequest{CampaignYaml: []byte(test.plan)}); status.Code(err) != test.code {
			t.Errorf("expected %v, got %v", test.code, err)
		}
	}
	session := deployGo2Presence(t, s, factory)
	const name = "go2-front-people"
	if _, err := s.CampaignDeploy(ctx, &agentpbv2.DataCampaignDeployRequest{CampaignYaml: []byte(strings.ReplaceAll(go2PresenceYAML, name, "other"))}); status.Code(err) != codes.AlreadyExists {
		t.Fatal("duplicate worker", err)
	}
	list, err := s.Campaigns(foreign, &agentpbv2.DataCampaignsRequest{})
	if err != nil || len(list.Campaigns) != 1 || list.Campaigns[0].Name != "people-all-cameras" {
		t.Fatal(list, err)
	}
	if _, err := s.CampaignInspect(foreign, &agentpbv2.DataCampaignInspectRequest{Name: name}); status.Code(err) != codes.PermissionDenied {
		t.Fatal(err)
	}
	if _, err := s.CampaignDisarm(foreign, &agentpbv2.DataCampaignDisarmRequest{Name: name}); status.Code(err) != codes.PermissionDenied {
		t.Fatal(err)
	}
	if _, err := s.CampaignRemove(foreign, &agentpbv2.DataCampaignRemoveRequest{Name: name}); status.Code(err) != codes.PermissionDenied {
		t.Fatal(err)
	}
	if _, err := s.CampaignTrigger(ctx, &agentpbv2.DataCampaignTriggerRequest{Name: name}); status.Code(err) != codes.FailedPrecondition {
		t.Fatal(err)
	}
	if _, err := s.CampaignDisarm(ctx, &agentpbv2.DataCampaignDisarmRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	receiveInference(t, session.closed)
	if _, err := s.CampaignArm(foreign, &agentpbv2.DataCampaignArmRequest{Name: name}); status.Code(err) != codes.PermissionDenied {
		t.Fatal(err)
	}
	// Same serial, new pairing after forget, must get new consent.
	p.mu.Lock()
	p.sessions["GO2TEST1"].pairedAt = time.Now().Add(time.Minute)
	p.mu.Unlock()
	if _, err := s.CampaignArm(ctx, &agentpbv2.DataCampaignArmRequest{Name: name}); status.Code(err) != codes.FailedPrecondition {
		t.Fatal(err)
	}
	if _, err := s.CampaignRemove(ctx, &agentpbv2.DataCampaignRemoveRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
}

func TestGo2PresenceScopedFrameAgeIsolationAndDisconnect(t *testing.T) {
	s, factory, normal, _, link := setupGo2Presence(t)
	ctx := unitreeTestContext()
	session := deployGo2Presence(t, s, factory)
	const serialID = "unitree:GO2TEST1:front"
	waitForCampaignState(t, "video and sport subscription", func() bool {
		link.mu.Lock()
		defer link.mu.Unlock()
		return slices.Equal(link.videoSub.topics, []string{go2PostureTopic, "video"}) && len(link.calls) == 0
	})
	for _, src := range s.manager.Sources(ctx) {
		if strings.HasPrefix(src.ID, "unitree:") {
			t.Fatal("robot added to global camera inventory")
		}
	}
	// Another campaign's open recording must not see even a Go2 model-input
	// ledger line or prediction. Its own empty detections remain available.
	if _, err := s.manager.Start(data.StartOptions{Name: "other", Sources: []string{"applications"}}); err != nil {
		t.Fatal(err)
	}
	recording, ok := s.manager.ActiveSession(data.AdHocEpisodeKey)
	if !ok {
		t.Fatal("missing unrelated recording")
	}
	first := time.Now().Add(-1500 * time.Millisecond)
	link.video <- unitree.VideoFrame{Received: first, AnnexB: []byte("synthetic-one")}
	link.video <- unitree.VideoFrame{Received: time.Now(), AnnexB: []byte("synthetic-two")}
	input, later := receiveInference(t, session.inputs), receiveInference(t, session.inputs)
	if input.SourceID != serialID || input.Encoding != "h264" || input.FrameID == 0 || later.FrameID == input.FrameID {
		t.Fatal(input, later)
	}
	result := inference.Result{Type: "prediction", SourceID: serialID, Generation: input.Generation, FrameID: input.FrameID, Width: 640, Height: 480,
		Detections: []inference.Detection{{Label: "person", Score: .9, Box: [4]float64{64, 48, 192, 240}}}}
	wrong := result
	wrong.Generation++
	session.results <- wrong
	wrong = result
	wrong.FrameID = 0
	session.results <- wrong
	session.results <- result
	session.results <- result
	result.FrameID, result.Detections = later.FrameID, nil
	session.results <- result
	read := func(reader context.Context) []json.RawMessage {
		t.Helper()
		response, err := s.Events(reader, &agentpbv2.DataEventsRequest{AppId: detectionApp, Event: detectionEvent, Replay: true})
		if err != nil {
			t.Fatal(err)
		}
		var rows []json.RawMessage
		if err := json.Unmarshal(response.EventsJson, &rows); err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(rows, func(row json.RawMessage) bool { return !bytes.Contains(row, []byte(serialID)) })
	}
	waitForCampaignState(t, "two live frames", func() bool { return len(read(ctx)) == 2 })
	rows := read(ctx)
	var got struct {
		ObservedAt time.Time `json:"observed_at"`
		AgeMS      int64     `json:"age_ms"`
		Attributes struct {
			TimeBasis  string                  `json:"time_basis"`
			Stationary *bool                   `json:"go2_standing_still"`
			Detections []data.PictureDetection `json:"detections"`
		} `json:"attributes"`
	}
	if err := json.Unmarshal(rows[0], &got); err != nil {
		t.Fatal(err)
	}
	if !got.ObservedAt.Equal(first) || got.AgeMS < 1500 || got.Attributes.TimeBasis != "gateway_frame_receipt" ||
		got.Attributes.Stationary == nil || *got.Attributes.Stationary || len(got.Attributes.Detections) != 1 ||
		got.Attributes.Detections[0].BoxNorm == nil || got.Attributes.Detections[0].BoxNorm[0] != .1 ||
		!bytes.Contains(rows[1], []byte(`"detections":[]`)) {
		t.Fatalf("incorrect live results: %s", rows)
	}
	if len(read(context.Background())) != 0 || len(read(unitreeTLSContext(t, "urn:wendy:org:43:user:fixture"))) != 0 {
		t.Fatal("unauthorized detections")
	}
	if _, err := s.manager.Stop(data.AdHocEpisodeKey); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(strings.TrimSuffix(recording.Directory, ".partial"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if bytes.Contains(b, []byte("unitree:")) || bytes.Contains(b, []byte("go2-front-people")) || bytes.Contains(b, []byte("synthetic-one")) {
			t.Errorf("Go2 input leaked into %s", d.Name())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(s.manager.ActiveEpisodeKeys()) != 0 {
		t.Fatal("prediction triggered a recording")
	}
	if err := link.Close(); err != nil {
		t.Fatal(err)
	}
	if len(read(ctx)) != 0 {
		t.Fatal("disconnected positions were still visible")
	}
	resp, err := s.Events(context.Background(), &agentpbv2.DataEventsRequest{AppId: detectionApp, Event: detectionEvent, Replay: true})
	if err != nil || bytes.Count(resp.EventsJson, []byte("people-all-cameras")) != 2 {
		t.Fatal("other cameras missing", err)
	}
	waitForCampaignState(t, "camera subscription released", func() bool {
		link.mu.Lock()
		defer link.mu.Unlock()
		return link.videoSub.cancelled && len(link.calls) == 0
	})
	select {
	case <-normal.closed:
		t.Fatal("other camera campaign stopped")
	default:
	}
}
