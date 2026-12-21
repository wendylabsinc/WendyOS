package services

import (
	"context"
	"encoding/json"
	"errors"
	"gopkg.in/yaml.v3"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/inference"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type inferenceTestAdapter struct {
	mu        sync.Mutex
	sources   []data.Source
	failStart bool
}

func (a *inferenceTestAdapter) Discover(context.Context) []data.Source {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]data.Source(nil), a.sources...)
}
func (a *inferenceTestAdapter) Start(context.Context, data.CaptureSession, []data.Source) (runningDataCapture, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failStart {
		return nil, errors.New("camera recorder failed")
	}
	return nil, nil
}

type inferenceTestVideo struct{}

func (inferenceTestVideo) SubscribeSensor(context.Context, string) (sensorSubscription, error) {
	return &inferenceTestSubscription{}, nil
}

type inferenceTestSubscription struct{ sent bool }

func (s *inferenceTestSubscription) Next(ctx context.Context) (SensorSample, error) {
	if !s.sent {
		s.sent = true
		return SensorSample{SampleID: 1, BootNanos: 2100, SelfContained: true, Payload: []byte("encoded frame"), Encoding: "h264"}, nil
	}
	<-ctx.Done()
	return SensorSample{}, ctx.Err()
}
func (*inferenceTestSubscription) Close() {}

type inferenceTestSession struct {
	mu      sync.Mutex
	results chan inference.Result
	inputs  chan inference.Input
	closed  chan struct{}
	stopped bool
	err     error
}

func (s *inferenceTestSession) Send(input inference.Input) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errors.New("closed")
	}
	if !input.End {
		s.inputs <- input
	}
	return nil
}
func (s *inferenceTestSession) Results() <-chan inference.Result { return s.results }
func (s *inferenceTestSession) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
func (s *inferenceTestSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopped {
		s.stopped = true
		close(s.closed)
	}
	return nil
}

type inferenceTestFactory struct{ sessions chan *inferenceTestSession }

func (f *inferenceTestFactory) Start(context.Context, data.CampaignInference) (inference.Session, error) {
	s := &inferenceTestSession{results: make(chan inference.Result, 16), inputs: make(chan inference.Input, 16), closed: make(chan struct{})}
	f.sessions <- s
	return s, nil
}

type inferenceTestSender struct {
	requests chan DetectionNotification
}

func (s *inferenceTestSender) Send(_ context.Context, _ string, request DetectionNotification) error {
	s.requests <- request
	return nil
}

func inferenceTestYAML(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("../../../../Examples/WendyDataPeople/campaign.yaml")
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.ReplaceAll(string(raw), "buffer: 10s", "buffer: 0s\n  drain: 0s"))
	raw = []byte(strings.ReplaceAll(string(raw), "  on: event\n  event: person_detected", "  on: event\n  event: person_detected\n  webhook: https://notifications.example/detections"))
	return raw
}

func receiveInference[T any](t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for inference")
		var zero T
		return zero
	}
}

func newInferenceTestService(t *testing.T, restore bool) (*DataService, *inferenceTestFactory, *inferenceTestSender, *inferenceTestAdapter) {
	t.Helper()
	factory := &inferenceTestFactory{sessions: make(chan *inferenceTestSession, 8)}
	service, sender, adapter := startInferenceTestService(t, factory, nil, restore)
	return service, factory, sender, adapter
}

// startInferenceTestService starts campaign inference on factory, with warn,
// when set, receiving the data manager's warnings from the start.
func startInferenceTestService(t *testing.T, factory inference.Factory, warn func(string), restore bool) (*DataService, *inferenceTestSender, *inferenceTestAdapter) {
	t.Helper()
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if warn != nil {
		manager.SetWarnLogger(warn)
	}
	service := NewDataService(manager)
	adapter := &inferenceTestAdapter{sources: []data.Source{
		{ID: "v4l2:/dev/video0", Kind: "camera", Healthy: true},
		{ID: "ipcamera:1000000", Kind: "camera", Healthy: true},
		{ID: "ipcamera:1000001", Kind: "camera", Healthy: false, Detail: "credentials required"},
	}}
	service.addAdapter(adapter)
	service.video = inferenceTestVideo{}
	sender := &inferenceTestSender{requests: make(chan DetectionNotification, 8)}
	if restore {
		if _, err := manager.DeployCampaign(inferenceTestYAML(t)); err != nil {
			t.Fatal(err)
		}
	}
	stop := service.StartCampaignInference(context.Background(), factory, sender)
	t.Cleanup(func() {
		stop()
		for _, key := range manager.ActiveEpisodeKeys() {
			_, _ = service.stopCapture(context.Background(), key)
		}
	})
	if !restore {
		if _, err := service.CampaignDeploy(context.Background(), &agentpbv2.DataCampaignDeployRequest{CampaignYaml: inferenceTestYAML(t)}); err != nil {
			t.Fatal(err)
		}
	}
	return service, sender, adapter
}

func TestAgentInferenceAllCamerasRecordAndNotify(t *testing.T) {
	service, factory, sender, _ := newInferenceTestService(t, false)
	session := receiveInference(t, factory.sessions)
	first, second := receiveInference(t, session.inputs), receiveInference(t, session.inputs)
	if first.SourceID == second.SourceID {
		t.Fatal("only one camera was subscribed")
	}
	result := func(input inference.Input) inference.Result {
		return inference.Result{Type: "prediction", SourceID: input.SourceID, Generation: input.Generation, Detections: []inference.Detection{{Label: "person", Score: .99, Box: [4]float64{1, 2, 3, 4}}}}
	}
	session.results <- result(first)
	notification1 := receiveInference(t, sender.requests)
	if len(notification1.Detections) != 1 || notification1.Detections[0] != (data.NotificationDetection{Label: "person", Score: .99}) {
		t.Fatalf("detection notification lacks its detections: %+v", notification1.Detections)
	}
	session.results <- result(second)
	notification2 := receiveInference(t, sender.requests)
	if notification1.ID == notification2.ID {
		t.Fatal("different cameras shared a notification ID")
	}
	retained, _, _, err := service.manager.Notifications("", "", "", true)
	if err != nil || len(retained) != 2 || retained[0].ID != notification1.ID || retained[1].ID != notification2.ID || retained[0].OccurredAt == "" {
		t.Fatalf("detection notifications were not durably retained: %v %v", retained, err)
	}

	episodes := service.manager.ActiveEpisodeKeys()
	if len(episodes) != 1 {
		t.Fatalf("two detections should share one episode: %v", episodes)
	}
	current := service.manager.Status()
	if current == nil || len(current.Sources) != 3 {
		t.Fatalf("episode must record both cameras and applications: %+v", current)
	}
	if current.Trigger.Notify != nil {
		t.Fatal("immediate notification incorrectly forwarded as ingest notification intent")
	}
	// Repeated positive frames must not retrigger notification.
	session.results <- result(first)
	select {
	case <-sender.requests:
		t.Fatal("standing person retriggered notification")
	case <-time.After(50 * time.Millisecond):
	}
	inspection, err := service.CampaignInspect(context.Background(), &agentpbv2.DataCampaignInspectRequest{Name: "people-all-cameras"})
	if err != nil {
		t.Fatal(err)
	}
	var plan data.Campaign
	if err := json.Unmarshal(inspection.PlanJson, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.InferenceStatus.State != "running" || !strings.Contains(plan.InferenceStatus.Sources["ipcamera:1000001"], "credentials") {
		t.Fatalf("missing runtime health: %+v", plan.InferenceStatus)
	}
}

func TestAgentInferenceDespiteUnpublishedROS2Topic(t *testing.T) {
	service, factory, arming := newCampaignStateService(t, t.TempDir())
	yaml := strings.Replace(liveCampaignYAML, `camera: "*"`, "camera: \"*\"\n    capture: {store: detections}\n  - ros2: /scan", 1)
	key := mustDeploy(t, service, strings.Replace(yaml, "after_trigger: 50ms", "after_trigger: 1h", 1)).GetName()
	session := receiveInference(t, factory.sessions)
	input := receiveInference(t, session.inputs)
	if input.SourceID != "v4l2:/dev/video0" {
		t.Fatalf("unexpected camera: %s", input.SourceID)
	}
	session.results <- inference.Result{
		Type: "prediction", SourceID: input.SourceID, Generation: input.Generation, Width: 640, Height: 480,
		Detections: []inference.Detection{{Label: "person", Score: .99, Box: [4]float64{64, 48, 224, 360}}},
	}
	waitForCampaignState(t, "the detector to trigger an episode", func() bool {
		_, active := service.manager.ActiveSession(key)
		return active
	})
	manifest := service.manager.Status()
	var applications, missing bool
	for _, stats := range manifest.Sources {
		switch {
		case stats.Source.ID == "applications":
			applications = true
		case strings.HasSuffix(stats.Source.ID, "/scan") && !stats.Source.Healthy:
			missing = true
		case stats.Source.Kind == "camera":
			t.Fatalf("detections-only campaign recorded a camera: %+v", stats)
		}
	}
	if !applications || !missing || arming.armCount() != 0 {
		t.Fatalf("expected application records, an absent ROS topic and no camera pre-roll, got %+v and %d arms", manifest.Sources, arming.armCount())
	}
}

func TestAgentInferenceRestoresAndDiscoversNewCamera(t *testing.T) {
	_, factory, _, adapter := newInferenceTestService(t, true)
	session := receiveInference(t, factory.sessions)
	receiveInference(t, session.inputs)
	receiveInference(t, session.inputs)
	adapter.mu.Lock()
	adapter.sources[2].Healthy = true
	adapter.mu.Unlock()
	added := receiveInference(t, session.inputs)
	if added.SourceID != "ipcamera:1000001" {
		t.Fatalf("recovered camera not subscribed: %+v", added)
	}
}

func TestAgentInferenceRestartsExitedWorker(t *testing.T) {
	_, factory, _, _ := newInferenceTestService(t, true)
	first := receiveInference(t, factory.sessions)
	close(first.results)
	second := receiveInference(t, factory.sessions)
	receiveInference(t, first.closed)
	if first == second {
		t.Fatal("exited model worker was reused")
	}
	one, two := receiveInference(t, second.inputs), receiveInference(t, second.inputs)
	if one.SourceID == two.SourceID {
		t.Fatal("replacement worker lost a camera")
	}
}

func TestAgentInferenceRedeployStopsOldRevision(t *testing.T) {
	service, factory, sender, _ := newInferenceTestService(t, false)
	first := receiveInference(t, factory.sessions)
	input := receiveInference(t, first.inputs)
	old, err := service.manager.Campaign("people-all-cameras")
	if err != nil {
		t.Fatal(err)
	}
	updated := []byte(strings.ReplaceAll(string(inferenceTestYAML(t)), "threshold: 0.9", "threshold: 0.8"))
	if _, err := service.CampaignDeploy(context.Background(), &agentpbv2.DataCampaignDeployRequest{CampaignYaml: updated}); err != nil {
		t.Fatal(err)
	}
	second := receiveInference(t, factory.sessions)
	receiveInference(t, first.closed)
	accepted, err := service.triggerInference(context.Background(), old, data.ApplicationRecord{Version: 1, Type: "event", Name: "person_detected"})
	if accepted || err != nil {
		t.Fatalf("retired revision triggered: %v, %v", accepted, err)
	}
	// Retired stream generations cannot be attributed to a new worker.
	second.results <- inference.Result{Type: "prediction", SourceID: input.SourceID, Generation: 999999, Detections: []inference.Detection{{Label: "person", Score: 1}}}
	disabled := []byte(strings.ReplaceAll(string(updated), "enabled: true", "enabled: false"))
	if _, err := service.CampaignDeploy(context.Background(), &agentpbv2.DataCampaignDeployRequest{CampaignYaml: disabled}); err != nil {
		t.Fatal(err)
	}
	receiveInference(t, second.closed)
	select {
	case <-sender.requests:
		t.Fatal("stale result sent notification")
	default:
	}
	if len(service.manager.ActiveEpisodeKeys()) != 0 {
		t.Fatal("stale result started recording")
	}
}

func TestInferenceDisabledWaitsForRetiredWorker(t *testing.T) {
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old, err := data.ParseCampaign(inferenceTestYAML(t))
	if err != nil {
		t.Fatal(err)
	}
	old.Notify = &data.CampaignNotify{On: data.NotifyOnDetection}
	disabled := old
	config := *old.Inference
	enabled := false
	config.Enabled = &enabled
	disabled.Inference = &config
	raw, err := yaml.Marshal(disabled)
	if err != nil {
		t.Fatal(err)
	}
	disabled, err = manager.DeployCampaign(raw)
	if err != nil {
		t.Fatal(err)
	}
	canceled, done := make(chan struct{}), make(chan struct{})
	service := NewDataService(manager)
	service.inference = &campaignInferenceManager{service: service, jobs: map[string]*campaignInferenceJob{
		old.Name: {campaign: old, cancel: func() { close(canceled) }, done: done, status: data.InferenceStatus{State: "running"}},
	}}
	state := func() string {
		t.Helper()
		message, err := service.campaignMessage(disabled)
		if err != nil {
			t.Fatal(err)
		}
		var plan data.Campaign
		if err := json.Unmarshal(message.PlanJson, &plan); err != nil {
			t.Fatal(err)
		}
		return plan.InferenceStatus.State
	}
	if got := state(); got != "stopping" {
		t.Fatalf("before cancellation: %s", got)
	}
	reconciled := make(chan struct{})
	go func() { defer close(reconciled); service.inference.reconcile(context.Background()) }()
	receiveInference(t, canceled)
	if got := state(); got != "stopping" {
		t.Fatalf("before process exit: %s", got)
	}
	close(done)
	receiveInference(t, reconciled)
	if got := state(); got != "disabled" {
		t.Fatalf("after process exit: %s", got)
	}
}

func TestAgentInferencePresenceAndFiltering(t *testing.T) {
	campaign, err := data.ParseCampaign(inferenceTestYAML(t))
	if err != nil {
		t.Fatal(err)
	}
	config := campaign.Inference
	now := time.Now()
	p := &inferencePresence{}
	if p.observe(false, now, config, 0) || !p.observe(true, now.Add(time.Second), config, 0) || p.observe(true, now.Add(40*time.Second), config, 0) {
		t.Fatal("presence edge incorrect")
	}
	p.observe(false, now.Add(41*time.Second), config, 0)
	p.observe(false, now.Add(100*time.Second), config, 0) // outage is not empty time
	if p.observe(true, now.Add(101*time.Second), config, 0) {
		t.Fatal("outage rearmed detection")
	}
	p.observe(false, now.Add(102*time.Second), config, 0)
	p.observe(false, now.Add(107*time.Second), config, 0)
	if !p.observe(true, now.Add(108*time.Second), config, 0) {
		t.Fatal("empty observations did not rearm")
	}
	filtered, err := validateDetections(config, []inference.Detection{{Label: "cat", Score: 1}, {Label: "person", Score: .5}, {Label: "person", Score: .99}})
	if err != nil || len(filtered) != 1 {
		t.Fatalf("incorrect label/threshold filtering: %v, %v", filtered, err)
	}
}

// A model slower than the 5 s the presence allows between observations, such
// as a Transformers model that takes 9 s a frame on a Jetson Orin Nano's CPU,
// raised its event once and never again: every observation looked like the
// end of an outage, so no run of empty frames ever lasted clear_after.
func TestPresenceClearsWhenTheModelIsSlowerThanTheGapAllowance(t *testing.T) {
	campaign, err := data.ParseCampaign(inferenceTestYAML(t))
	if err != nil {
		t.Fatal(err)
	}
	config := campaign.Inference // rate 1, clear_after 5s, cooldown 30s
	start := time.Now()
	round := scoringRound(1, 9000)
	frame := func(n int) time.Time { return start.Add(time.Duration(n) * 9 * time.Second) }
	p := &inferencePresence{}
	if !p.observe(true, frame(0), config, round) {
		t.Fatal("the first detection did not raise the event")
	}
	if p.observe(true, frame(1), config, round) {
		t.Fatal("a person who stayed raised the event again")
	}
	p.observe(false, frame(2), config, round)
	p.observe(false, frame(3), config, round) // Empty for 9 s; clear_after is 5 s.
	if p.present {
		t.Fatal("two empty frames 9 s apart did not clear the presence")
	}
	if !p.observe(true, frame(5), config, round) { // 45 s after the first event; the cooldown is 30 s.
		t.Fatal("a later detection did not raise the event again")
	}

	// An outage is still not empty time: the camera went away for a minute,
	// far longer than the model's round.
	p.observe(false, frame(6), config, round)
	outage := frame(6).Add(time.Minute)
	p.observe(false, outage, config, round)
	if !p.present {
		t.Fatal("an outage counted as empty time")
	}
	p.observe(false, outage.Add(9*time.Second), config, round)
	if p.present {
		t.Fatal("empty frames after the outage did not clear the presence")
	}

	// Two cameras scored in turn are each seen every 18 s.
	if round := scoringRound(2, 9000); round != 18*time.Second {
		t.Fatalf("round of two cameras = %s", round)
	}
	// A prediction that does not say how long it took keeps the old allowance.
	if round := scoringRound(1, 0); round != 0 {
		t.Fatalf("round without an inference time = %s", round)
	}
}

// The same through the job, as reported: at rate 1, a model that takes 9 s a
// frame notified once and never again, however often the person came back.
func TestAgentInferenceWithASlowModelRaisesItsEventAgain(t *testing.T) {
	// One observation per prediction, 9 s after the one before; the last
	// comes 45 s after the first event, past the 30 s cooldown.
	seconds := []int{0, 9, 18, 27, 45}
	start := time.Now()
	var mu sync.Mutex
	observed := 0
	previous := inferenceNow
	inferenceNow = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now := start.Add(time.Duration(seconds[min(observed, len(seconds)-1)]) * time.Second)
		observed++
		return now
	}
	t.Cleanup(func() { inferenceNow = previous })

	_, factory, sender, _ := newInferenceTestService(t, true)
	session := receiveInference(t, factory.sessions)
	input := receiveInference(t, session.inputs)
	receiveInference(t, session.inputs)
	frame := func(people int) {
		result := inference.Result{Type: "prediction", SourceID: input.SourceID, Generation: input.Generation, InferMs: 9000}
		for range people {
			result.Detections = append(result.Detections, inference.Detection{Label: "person", Score: .99})
		}
		session.results <- result
	}
	frame(1)
	first := receiveInference(t, sender.requests)
	frame(1) // The person stays,
	frame(0) // leaves,
	frame(0) // is gone for 9 s, longer than clear_after,
	frame(1) // and comes back.
	second := receiveInference(t, sender.requests)
	if first.ID == second.ID || second.SourceID != input.SourceID {
		t.Fatalf("second event %+v after %+v", second, first)
	}
	select {
	case extra := <-sender.requests:
		t.Fatalf("a person who stayed raised the event again: %+v", extra)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestAgentInferenceDeploymentRequiresRuntime(t *testing.T) {
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := NewDataService(manager)
	_, err = service.CampaignDeploy(context.Background(), &agentpbv2.DataCampaignDeployRequest{CampaignYaml: inferenceTestYAML(t)})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unavailable runtime deployed silently: %v", err)
	}
}

func TestAgentInferenceRecordingFailureStillNotifies(t *testing.T) {
	service, factory, sender, adapter := newInferenceTestService(t, false)
	adapter.mu.Lock()
	adapter.failStart = true
	adapter.mu.Unlock()
	session := receiveInference(t, factory.sessions)
	input := receiveInference(t, session.inputs)
	session.results <- inference.Result{Type: "prediction", SourceID: input.SourceID, Generation: input.Generation, Detections: []inference.Detection{{Label: "person", Score: .99}}}
	request := receiveInference(t, sender.requests)
	if request.SourceID != input.SourceID {
		t.Fatal("notification lost camera identity")
	}
	if len(service.manager.ActiveEpisodeKeys()) != 0 {
		t.Fatal("failed recorder left an active episode")
	}
}

func TestAgentInferenceCloudCommitNotificationStaysInManifest(t *testing.T) {
	service, factory, sender, _ := newInferenceTestService(t, false)
	receiveInference(t, factory.sessions)
	raw, err := os.ReadFile("../../../../Examples/WendyDataPeople/campaign.yaml")
	if err != nil {
		t.Fatal(err)
	}
	raw = []byte(strings.ReplaceAll(string(raw), "  on: event\n  event: person_detected", "  on: episode_committed"))
	if _, err := service.CampaignDeploy(context.Background(), &agentpbv2.DataCampaignDeployRequest{CampaignYaml: raw}); err != nil {
		t.Fatal(err)
	}
	session := receiveInference(t, factory.sessions)
	input := receiveInference(t, session.inputs)
	session.results <- inference.Result{Type: "prediction", SourceID: input.SourceID, Generation: input.Generation, Detections: []inference.Detection{{Label: "person", Score: .99}}}
	deadline := time.Now().Add(2 * time.Second)
	for service.manager.Status() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	manifest := service.manager.Status()
	if manifest == nil || manifest.Trigger.Notify == nil || manifest.Trigger.Notify.On != data.NotifyOnEpisodeCommitted {
		t.Fatalf("cloud ingest notification intent missing: %+v", manifest)
	}
	select {
	case <-sender.requests:
		t.Fatal("cloud-commit plan sent an immediate webhook")
	default:
	}
}

type retryInferenceSender struct{ ids chan string }

func (s *retryInferenceSender) Send(_ context.Context, _ string, request DetectionNotification) error {
	s.ids <- request.ID
	if len(s.ids) == 1 {
		return errors.New("connection interrupted")
	}
	return nil
}

func TestAgentInferenceNotificationRetryKeepsIdentity(t *testing.T) {
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sender := &retryInferenceSender{ids: make(chan string, 4)}
	campaign, err := data.ParseCampaign(inferenceTestYAML(t))
	if err != nil {
		t.Fatal(err)
	}
	job := &campaignInferenceJob{owner: &campaignInferenceManager{service: NewDataService(manager), sender: sender}, campaign: campaign}
	request := detectionNotification(campaign, "v4l2:/dev/video0", []inference.Detection{{Label: "person", Score: .9}})
	queue := make(chan DetectionNotification, 1)
	queue <- request
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); job.notifications(ctx, queue) }()
	deadline := time.Now().Add(3 * time.Second)
	for len(sender.ids) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	receiveInference(t, done)
	if len(sender.ids) != 2 {
		t.Fatal("notification was not retried")
	}
	if <-sender.ids != request.ID || <-sender.ids != request.ID {
		t.Fatal("retry changed notification UUID")
	}
	if job.status.NotificationError != "" {
		t.Fatalf("successful retry must clear notification error: %s", job.status.NotificationError)
	}
}

func TestAgentInferenceNamedEventFiltersModelDetections(t *testing.T) {
	service, factory, sender, _ := newInferenceTestService(t, false)
	raw := strings.ReplaceAll(string(inferenceTestYAML(t)), "  event: person_detected\n  webhook:", "  event: other_event\n  webhook:")
	if _, err := service.CampaignDeploy(context.Background(), &agentpbv2.DataCampaignDeployRequest{CampaignYaml: []byte(raw)}); err != nil {
		t.Fatal(err)
	}
	var session *inferenceTestSession
	for {
		session = receiveInference(t, factory.sessions)
		// A session from the first deployment may have started before redeploy.
		select {
		case <-session.closed:
			continue
		default:
		}
		service.inference.mu.Lock()
		job := service.inference.jobs["people-all-cameras"]
		ready := job != nil && job.campaign.Notify.Event == "other_event"
		service.inference.mu.Unlock()
		if ready {
			break
		}
		receiveInference(t, session.closed)
	}
	input := receiveInference(t, session.inputs)
	session.results <- inference.Result{Type: "prediction", SourceID: input.SourceID, Generation: input.Generation, Detections: []inference.Detection{{Label: "person", Score: .99, Box: [4]float64{1, 2, 3, 4}}}}
	deadline := time.Now().Add(3 * time.Second)
	for len(service.manager.ActiveEpisodeKeys()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(service.manager.ActiveEpisodeKeys()) == 0 {
		t.Fatal("model event was not processed")
	}
	select {
	case request := <-sender.requests:
		t.Fatalf("nonmatching model event notified: %+v", request)
	case <-time.After(100 * time.Millisecond):
	}
	service.observeApplicationRecord("test-app", data.ApplicationRecord{Version: 1, Type: "prediction", Name: "other_event"})
	service.observeApplicationRecord("test-app", data.ApplicationRecord{Version: 1, Type: "event", Name: "unrelated"})
	service.observeApplicationRecord("test-app", data.ApplicationRecord{Version: 1, Type: "event", Name: "other_event"})
	request := receiveInference(t, sender.requests)
	if request.Event != "other_event" {
		t.Fatalf("wrong event: %+v", request)
	}
	select {
	case extra := <-sender.requests:
		t.Fatalf("unexpected notification: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestAgentInferenceEventNotificationWithoutModelOrUpload(t *testing.T) {
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	campaign, err := data.ParseCampaign(inferenceTestYAML(t))
	if err != nil {
		t.Fatal(err)
	}
	campaign.Inference = nil
	campaign.Upload.When = "manual"
	campaign.Capture.Triggers[0].Event = "record_requested"
	raw, err := yaml.Marshal(campaign)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.DeployCampaign(raw); err != nil {
		t.Fatal(err)
	}
	service := NewDataService(manager)
	sender := &inferenceTestSender{requests: make(chan DetectionNotification, 8)}
	stop := service.StartCampaignInference(context.Background(), nil, sender)
	defer stop()
	deadline := time.Now().Add(3 * time.Second)
	for {
		service.inference.mu.Lock()
		ready := service.inference.jobs[campaign.Name] != nil
		service.inference.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("notification job not restored")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// No matching capture trigger: this named event still sends its notification.
	service.observeApplicationRecord("test-app", data.ApplicationRecord{Version: 1, Type: "event", Name: "person_detected"})
	if request := receiveInference(t, sender.requests); request.Event != "person_detected" {
		t.Fatalf("wrong event: %+v", request)
	}
	if len(manager.ActiveEpisodeKeys()) != 0 {
		t.Fatal("notification created an episode")
	}
	retained, _, _, err := manager.Notifications("", "", "", true)
	if err != nil || len(retained) != 1 || retained[0].Event != "person_detected" || retained[0].OccurredAt == "" {
		t.Fatalf("named event notification was not durably retained: %v %v", retained, err)
	}
}

func TestModelFreeCampaignInspectIncludesNotificationError(t *testing.T) {
	campaign, err := data.ParseCampaign(inferenceTestYAML(t))
	if err != nil {
		t.Fatal(err)
	}
	campaign.Inference = nil
	campaign.Revision = "notification-only"
	campaign.Notify.On = data.NotifyOnEvent
	service := &DataService{}
	service.inference = &campaignInferenceManager{jobs: map[string]*campaignInferenceJob{
		campaign.Name: {campaign: campaign, status: data.InferenceStatus{State: "running", NotificationError: "delivery failed"}},
	}}
	message, err := service.campaignMessage(campaign)
	if err != nil {
		t.Fatal(err)
	}
	var inspected data.Campaign
	if err := json.Unmarshal(message.PlanJson, &inspected); err != nil {
		t.Fatal(err)
	}
	if inspected.InferenceStatus == nil || inspected.InferenceStatus.NotificationError != "delivery failed" || inspected.InferenceStatus.State != "running" {
		t.Fatalf("missing model-free notification status: %+v", inspected.InferenceStatus)
	}
}

func TestDetectionNotificationKeepsTopFiveByScore(t *testing.T) {
	campaign, err := data.ParseCampaign(inferenceTestYAML(t))
	if err != nil {
		t.Fatal(err)
	}
	var detections []inference.Detection
	for _, score := range []float64{.5, .9, .7, .95, .6, .8, .55} {
		detections = append(detections, inference.Detection{Label: "person", Score: score, Box: [4]float64{1, 2, 3, 4}})
	}
	notification := detectionNotification(campaign, "v4l2:/dev/video0", detections)
	if notification.Count != 7 {
		t.Fatalf("count = %d, want every accepted detection", notification.Count)
	}
	want := []float64{.95, .9, .8, .7, .6}
	if len(notification.Detections) != len(want) {
		t.Fatalf("kept %d detections, want 5", len(notification.Detections))
	}
	for i, detection := range notification.Detections {
		if detection.Label != "person" || detection.Score != want[i] {
			t.Fatalf("detections[%d] = %+v, want person %.2f", i, detection, want[i])
		}
	}
}
