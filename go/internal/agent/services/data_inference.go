package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/inference"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type inferenceVideo interface {
	SubscribeSensor(context.Context, string) (sensorSubscription, error)
}

type campaignInferenceManager struct {
	service *DataService
	factory inference.Factory
	sender  CampaignNotificationSender
	wake    chan struct{}
	mu      sync.Mutex
	jobs    map[string]*campaignInferenceJob
	ctx     context.Context
	// reconcileMu runs one pass at a time: a pass that read the plans before
	// a removal must not restart a job that a later pass, run for that
	// removal, has just retired.
	reconcileMu sync.Mutex
}

type campaignInferenceJob struct {
	owner          *campaignInferenceManager
	campaign       data.Campaign
	cancel         context.CancelFunc
	done           chan struct{}
	queue          chan DetectionNotification
	mu             sync.Mutex
	status         data.InferenceStatus
	generations    map[string]uint64
	go2Frames      *go2FrameWindow
	nextGeneration atomic.Uint64
	// pace outlives a worker, so a restarted one is not reported as too slow
	// a second time.
	pace inferencePace
	// scoringSince is when the running model process started, which is where
	// its count of scored frames begins.
	scoringSince time.Time
}

// StartCampaignInference restores persisted inference plans and supervises their
// workers until shutdown. The returned stop function waits for processes and
// camera subscriptions to exit before the video service is shut down.
func (s *DataService) StartCampaignInference(ctx context.Context, factory inference.Factory, sender CampaignNotificationSender) func() {
	ctx, cancel := context.WithCancel(ctx)
	manager := &campaignInferenceManager{service: s, factory: factory, sender: sender, wake: make(chan struct{}, 1), ctx: ctx, jobs: map[string]*campaignInferenceJob{}}
	s.inference = manager // Configured once, before registering the RPC server.
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer manager.stopAll()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			manager.reconcile(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-manager.wake:
			}
		}
	}()
	return func() { cancel(); <-done }
}

func (m *campaignInferenceManager) stopAll() {
	m.mu.Lock()
	jobs := make([]*campaignInferenceJob, 0, len(m.jobs))
	for _, job := range m.jobs {
		jobs = append(jobs, job)
	}
	m.mu.Unlock()
	for _, job := range jobs {
		job.cancel()
	}
	for _, job := range jobs {
		<-job.done
		m.mu.Lock()
		if m.jobs[job.campaign.Name] == job {
			delete(m.jobs, job.campaign.Name)
		}
		m.mu.Unlock()
	}
}

func (m *campaignInferenceManager) reconcile(ctx context.Context) {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	campaigns, err := m.service.manager.Campaigns()
	if err != nil {
		m.service.manager.Warnf("reading inference campaigns: %v", err)
		return
	}
	wanted := map[string]data.Campaign{}
	for _, campaign := range campaigns {
		if campaign.Go2LiveOnly && !m.service.go2Ready(campaign) {
			continue
		}
		if campaign.State == "armed" && (campaign.Inference.IsEnabled() || campaign.Notify != nil && campaign.Notify.On == data.NotifyOnEvent) {
			wanted[campaign.Name] = campaign
		}
	}
	m.mu.Lock()
	var retired []*campaignInferenceJob
	for name, job := range m.jobs {
		campaign, ok := wanted[name]
		if ok && campaign.Revision == job.campaign.Revision && (!campaign.Go2LiveOnly ||
			campaign.Go2Binding != nil && job.campaign.Go2Binding != nil && *campaign.Go2Binding == *job.campaign.Go2Binding) {
			continue
		}
		job.cancel()
		retired = append(retired, job)
	}
	m.mu.Unlock()
	for _, job := range retired {
		<-job.done
		m.mu.Lock()
		if m.jobs[job.campaign.Name] == job {
			delete(m.jobs, job.campaign.Name)
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, campaign := range wanted {
		if m.jobs[name] != nil || ctx.Err() != nil {
			continue
		}
		child, cancel := context.WithCancel(ctx)
		job := &campaignInferenceJob{owner: m, campaign: campaign, cancel: cancel, done: make(chan struct{}), queue: make(chan DetectionNotification, 16), generations: map[string]uint64{}, status: data.InferenceStatus{State: "loading", Sources: map[string]string{}}}
		m.jobs[name] = job
		go job.supervise(child)
	}
}

// reconcileNow runs one pass in the caller's goroutine; it returns once the
// jobs it retired have stopped.
func (m *campaignInferenceManager) reconcileNow() { m.reconcile(m.ctx) }

// wakeNow asks the loop for a pass without waiting for it.
func (m *campaignInferenceManager) wakeNow() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// campaignJobKey is the jobs key of a campaign's inference. Lookups from
// outside reconcile go through it, so a change of key reaches all of them.
func campaignJobKey(name string) string { return name }

// Keep retired jobs visible until their process and camera subscriptions exit.
// Persisting enabled:false only requests shutdown; it does not complete it.
func (m *campaignInferenceManager) inferenceActive(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	job := m.jobs[name]
	if job == nil || !job.campaign.Inference.IsEnabled() {
		return false
	}
	select {
	case <-job.done:
		return false
	default:
		return true
	}
}

func (m *campaignInferenceManager) snapshot(name, revision string) *data.InferenceStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	job := m.jobs[name]
	if job == nil || job.campaign.Revision != revision {
		return &data.InferenceStatus{State: "stopped"}
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	snapshot := job.status
	snapshot.LatestLabels = maps.Clone(job.status.LatestLabels)
	snapshot.Sources = map[string]string{}
	for source, state := range job.status.Sources {
		snapshot.Sources[source] = state
	}
	snapshot.Accelerator = acceleratorSnapshot(job.status.Accelerator, time.Now())
	if job.status.Throughput != nil {
		throughput := *job.status.Throughput
		snapshot.Throughput = &throughput
	}
	return &snapshot
}

func (j *campaignInferenceJob) setState(state string, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.status.State = state
	j.status.Error = ""
	if err != nil {
		j.status.Error = err.Error()
	}
}
func (j *campaignInferenceJob) sourceState(source, state string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.status.Sources[source] = state
}

func (j *campaignInferenceJob) supervise(ctx context.Context) {
	defer close(j.done)
	ctx, cancel := context.WithCancel(ctx)
	notifyDone := make(chan struct{})
	go func() { defer close(notifyDone); j.notifications(ctx, j.queue) }()
	defer func() { cancel(); <-notifyDone }()
	if !j.campaign.Inference.IsEnabled() {
		j.setState("running", nil)
		<-ctx.Done()
		return
	}
	// The last reason a worker could not start. A worker that cannot start
	// fails the same way at every retry, such as a tensorrt campaign on a
	// device without TensorRT, so the reason is logged when it changes.
	lastStartFailure := ""
	for ctx.Err() == nil {
		j.setState("loading", nil)
		// A new process reports its own accelerator; the last one's is stale.
		j.mu.Lock()
		j.status.Accelerator, j.status.Stats, j.status.Throughput = nil, nil, nil
		j.mu.Unlock()
		err := j.run(ctx)
		if ctx.Err() != nil {
			return
		}
		j.setState("error", err)
		var startFailure inferenceStartError
		switch {
		case !errors.As(err, &startFailure):
			lastStartFailure = ""
			j.owner.service.manager.Warnf("campaign %q inference: %v; retrying in %s", j.campaign.Name, err, inferenceRetryDelay)
		case err.Error() != lastStartFailure:
			lastStartFailure = err.Error()
			j.owner.service.manager.Warnf("campaign %q inference: %v; retrying every %s, logged again when the reason changes", j.campaign.Name, err, inferenceRetryDelay)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(inferenceRetryDelay):
		}
	}
}

// inferenceRetryDelay is how long a failed worker waits to be started again.
// Behind a var for tests.
var inferenceRetryDelay = 5 * time.Second

// inferenceNow is when a prediction is observed. Behind a var for tests.
var inferenceNow = time.Now

// inferenceStartError is a worker that did not start, as opposed to one that
// started and then failed.
type inferenceStartError struct{ error }

func (e inferenceStartError) Unwrap() error { return e.error }

type inferenceSource struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (j *campaignInferenceJob) run(ctx context.Context) error {
	defer j.owner.service.detections.retire(j.campaign.Name, "")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if j.owner.factory == nil {
		return inferenceStartError{errors.New("model runtime is unavailable")}
	}
	session, err := j.owner.factory.Start(ctx, *j.campaign.Inference)
	if err != nil {
		return inferenceStartError{err}
	}
	j.mu.Lock()
	j.scoringSince = time.Now()
	j.mu.Unlock()
	sources := map[string]inferenceSource{}
	defer func() {
		cancel()
		// Close the process first: a blocked write to its stdin must be released
		// before waiting for a camera's subscription goroutine.
		_ = session.Close()
		for _, source := range sources {
			source.cancel()
			<-source.done
		}
	}()
	presence := map[string]*inferencePresence{}
	reconcile := func() {
		// Inference is independent of the episode's other inputs. A ROS 2
		// publisher that has not started yet must not stop camera scoring.
		var available, cameras []data.Source
		var resolveErr error
		selected := map[string]bool{}
		if j.campaign.Go2LiveOnly {
			if j.campaign.Go2Serial() != "" && j.campaign.Go2Binding != nil {
				selected[j.campaign.Sources[0].Camera] = true
			}
		} else {
			available = j.owner.service.manager.Sources(ctx)
			cameras, resolveErr = j.campaign.CameraListings(available)
			for _, camera := range cameras {
				if _, ok := cameraDeviceID(camera.ID); ok {
					selected[camera.ID] = true
				}
			}
		}
		for id, source := range sources {
			if selected[id] {
				continue
			}
			source.cancel()
			<-source.done
			j.mu.Lock()
			delete(j.generations, id)
			delete(j.status.Sources, id)
			j.mu.Unlock()
			delete(sources, id)
			// Keep presence and cooldown across temporary camera loss.
		}
		for _, source := range available {
			if source.Kind == "camera" && !source.Healthy {
				j.sourceState(source.ID, "unavailable: "+source.Detail)
			}
		}
		changed := false
		for id := range selected {
			if _, ok := sources[id]; ok {
				continue
			}
			child, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			sources[id] = inferenceSource{stop, done}
			if presence[id] == nil {
				presence[id] = &inferencePresence{}
			}
			changed = true
			go func(id string) { defer close(done); j.stream(child, session, id) }(id)
		}
		if resolveErr != nil {
			j.setState("waiting_for_cameras", resolveErr)
		} else if len(sources) == 0 {
			j.setState("waiting_for_cameras", nil)
		} else {
			j.setState("running", nil)
		}
		if changed && !j.campaign.Go2LiveOnly {
			if _, active := j.owner.service.manager.ActiveSession(j.campaign.Name); !active {
				j.owner.service.armCampaign(j.campaign)
			}
		}
	}
	reconcile()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			reconcile()
		case result, ok := <-session.Results():
			if !ok {
				// Why, with the tail of the worker's stderr.
				if err := session.Err(); err != nil {
					return err
				}
				return errors.New("model process exited")
			}
			if result.Type == "error" {
				return errors.New(result.Error)
			}
			if result.Type == "accelerator" {
				j.acceleratorState(result.Accelerator, result.Stats)
				continue
			}
			j.mu.Lock()
			generation, active := j.generations[result.SourceID]
			j.mu.Unlock()
			if !active || generation != result.Generation || ctx.Err() != nil {
				continue
			}
			if result.Type == "source_error" {
				j.owner.service.detections.retire(j.campaign.Name, result.SourceID)
				j.sourceState(result.SourceID, result.Error)
				continue
			}
			if result.Type != "prediction" {
				return errors.New("unexpected model result type")
			}
			detections, err := validateDetections(j.campaign.Inference, result.Detections)
			if err != nil {
				return err
			}
			j.sourceState(result.SourceID, "detecting")
			if j.campaign.Go2LiveOnly {
				// Never journal a prediction, trigger or input from this camera.
				// Other campaigns may be recording and uploading application data.
				boxes := addPicture(map[string]any{}, detections, result.Width, result.Height)
				j.mu.Lock()
				if g, ok := j.generations[result.SourceID]; ok && g == result.Generation && ctx.Err() == nil {
					j.publishGo2(result, boxes, time.Now())
				}
				j.mu.Unlock()
				continue
			}
			attributes := map[string]any{"campaign": j.campaign.Name, "source_id": result.SourceID, "model_version": j.campaign.Inference.Revision, "detections": detections,
				"input_reference_status": "encoded_stream_decode_does_not_preserve_sample_ids", "runtime_results_dropped": result.DroppedResults}
			if j.campaign.Inference.Task == "image-classification" {
				j.sourceState(result.SourceID, "classifying")
				classes := make([]map[string]any, 0, len(detections))
				for _, d := range detections {
					classes = append(classes, map[string]any{"label": d.Label, "score": d.Score})
				}
				attributes["detections"] = classes
				attributes["task"] = "image-classification"
			} else {
				picture := addPicture(attributes, detections, result.Width, result.Height)
				if j.campaign.Inference.Task == data.GroundedSegmentation {
					j.updateCameraLabels(result, picture, attributes)
				}
				// Publish every scored frame, including empty frames. The event
				// edge and notification cooldown below do not describe motion.
				// Disconnect may have invalidated this generation during
				// validation. Serialize publication with its removal.
				j.mu.Lock()
				if g, ok := j.generations[result.SourceID]; ok && g == result.Generation && ctx.Err() == nil {
					j.owner.service.detections.publish(j.campaign, result, picture, time.Now())
				}
				j.mu.Unlock()
			}
			j.predictionProvenance(attributes, result)
			record := data.ApplicationRecord{Version: 1, Type: "prediction", Model: j.campaign.Inference.Model, Attributes: attributes}
			if j.campaign.Inference.Task == data.GroundedSegmentation && result.SampleID != 0 && result.SampleBootNanos > 0 {
				attributes["input_reference_status"] = "matched_access_unit"
				attributes["sample_boottime_ns"] = result.SampleBootNanos
				record.Inputs = []data.SampleRef{{SourceID: result.SourceID, SampleID: result.SampleID}}
			}
			if _, err := j.owner.service.manager.RecordCampaignApplication(data.CampaignAppID(j.campaign.Name), record); err != nil {
				j.owner.service.manager.Warnf("recording campaign prediction: %v", err)
			}
			state := presence[result.SourceID]
			if state == nil || !state.observe(len(detections) > 0, inferenceNow(), j.campaign.Inference, scoringRound(len(sources), result.InferMs)) {
				continue
			}
			record.Type, record.Name = "event", j.campaign.Inference.Event
			if j.campaign.Inference.Task == data.GroundedSegmentation {
				// The device event inbox is size-limited. Keep masks in predictions.
				record.Attributes = maps.Clone(attributes)
				record.Attributes["detections"] = notificationDetections(detections)
			}
			accepted, triggerErr := j.owner.service.triggerInference(ctx, j.campaign, record)
			if !accepted {
				continue
			}
			if triggerErr != nil {
				j.owner.service.manager.Warnf("campaign %q detection could not start an episode: %v", j.campaign.Name, triggerErr)
			}
			if j.campaign.Notify != nil && (j.campaign.Notify.On == data.NotifyOnDetection || j.campaign.Notify.On == data.NotifyOnEvent && j.campaign.Notify.Event == record.Name) {
				request := detectionNotification(j.campaign, result.SourceID, detections)
				j.enqueueNotification(request)
			}
		}
	}
}

// updateCameraLabels publishes the frame only while its subscription is current.
func (j *campaignInferenceJob) updateCameraLabels(result inference.Result, picture []data.PictureDetection, attributes map[string]any) {
	attributes["task"] = data.GroundedSegmentation
	attributes["segmenter"] = "facebook/sam2.1-hiera-tiny"
	attributes["segmenter_revision"] = result.SegmenterRevision
	if result.DecodedBootNanos > 0 {
		attributes["frame_decoded_boottime_ns"] = result.DecodedBootNanos
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if generation, active := j.generations[result.SourceID]; !active || generation != result.Generation {
		return
	}
	if j.status.LatestLabels == nil {
		j.status.LatestLabels = make(map[string]data.CameraLabels)
	}
	j.status.LatestLabels[result.SourceID] = data.CameraLabels{
		ReceivedAt: time.Now().UTC(), DecodedBootNanos: result.DecodedBootNanos,
		SampleID: result.SampleID, SampleBootNanos: result.SampleBootNanos,
		Width: result.Width, Height: result.Height, Detections: picture,
	}
}

func (j *campaignInferenceJob) stream(ctx context.Context, session inference.Session, sourceID string) {
	for ctx.Err() == nil {
		generation := j.nextGeneration.Add(1)
		j.mu.Lock()
		j.generations[sourceID] = generation
		if j.campaign.Go2LiveOnly {
			j.go2Frames = &go2FrameWindow{}
		}
		j.mu.Unlock()
		j.sourceState(sourceID, "connecting")
		var subscription sensorSubscription
		var err error
		if j.campaign.Go2LiveOnly {
			subscription, err = j.subscribeGo2()
		} else {
			subscription, err = j.owner.service.video.SubscribeSensor(ctx, sourceID)
		}
		if err == nil {
			j.sourceState(sourceID, "streaming")
			for ctx.Err() == nil {
				timeout, cancel := context.WithTimeout(ctx, 30*time.Second)
				sample, nextErr := subscription.Next(timeout)
				cancel()
				if nextErr != nil {
					err = nextErr
					break
				}
				if len(sample.Payload) > 8<<20 {
					err = errors.New("camera sample exceeds inference limit of 8MiB")
					break
				}
				input := inference.Input{SourceID: sourceID, Generation: generation, Encoding: sample.Encoding, Payload: sample.Payload, Initialization: sample.DecoderInit, DroppedBefore: sample.DroppedBefore}
				if j.campaign.Go2LiveOnly {
					input.FrameID = sample.SampleID
				} else if j.campaign.Inference.Task == data.GroundedSegmentation && sample.SelfContained && sample.Encoding == "h264" {
					input.SampleID, input.SampleBootNanos = sample.SampleID, sample.BootNanos
				}
				err = session.Send(input)
				if err != nil {
					break
				}
				if j.campaign.Go2LiveOnly {
					continue
				}
				if err := j.owner.service.manager.RecordModelInput(data.ModelInput{AppID: data.CampaignAppID(j.campaign.Name), Model: j.campaign.Inference.Model, SourceID: sourceID, SampleID: sample.SampleID, BootNanos: sample.BootNanos, UncertaintyNanos: sample.UncertaintyNanos, PayloadBytes: len(sample.Payload), Encoding: sample.Encoding, SelfContained: sample.SelfContained, DroppedBefore: sample.DroppedBefore}); err != nil {
					j.owner.service.manager.Warnf("recording campaign model input: %v", err)
				}
			}
			subscription.Close()
			j.mu.Lock()
			delete(j.generations, sourceID)
			delete(j.status.LatestLabels, sourceID)
			j.owner.service.detections.retire(j.campaign.Name, sourceID)
			j.mu.Unlock()
			// An end marker tears down the decoder and its queued frames before reuse.
			_ = session.Send(inference.Input{SourceID: sourceID, Generation: generation, End: true})
		}
		if ctx.Err() != nil {
			return
		}
		j.sourceState(sourceID, fmt.Sprintf("reconnecting: %v", err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func validateDetections(config *data.CampaignInference, values []inference.Detection) ([]inference.Detection, error) {
	if len(values) > 100 || config.Task == data.GroundedSegmentation && len(values) > 8 {
		return nil, errors.New("model returned too many detections")
	}
	labels := map[string]bool{}
	for _, label := range config.Labels {
		labels[label] = true
	}
	out := []inference.Detection{}
	for _, detection := range values {
		if math.IsNaN(detection.Score) || math.IsInf(detection.Score, 0) || detection.Score < 0 || detection.Score > 1 {
			return nil, errors.New("invalid model detection score")
		}
		if config.Task == data.GroundedSegmentation && len(detection.Mask64) != 64*64/8 {
			return nil, errors.New("model returned an invalid 64x64 segmentation mask")
		}
		for _, coordinate := range detection.Box {
			if math.IsNaN(coordinate) || math.IsInf(coordinate, 0) {
				return nil, errors.New("invalid model detection box")
			}
		}
		if labels[detection.Label] && detection.Score >= config.Threshold {
			out = append(out, detection)
		}
	}
	return out, nil
}

type inferencePresence struct {
	present                            bool
	emptySince, lastObserved, lastSent time.Time
}

// scoringRound is how long the model takes to come back to a camera: the time
// it took to score one frame, for each of the cameras it scores in turn.
func scoringRound(cameras int, inferMs float64) time.Duration {
	return time.Duration(float64(cameras) * inferMs * float64(time.Millisecond))
}

// observe takes one scored frame of a camera and reports whether it raises
// the event. round is the scoringRound the frame was scored in.
func (p *inferencePresence) observe(detected bool, now time.Time, config *data.CampaignInference, round time.Duration) bool {
	// Frames further apart than this are the two sides of an outage, which is
	// not empty time. A model slower than its rate scores frames that far
	// apart all the time, so the allowance follows the model, at twice its
	// round. Before, such a model never saw clear_after of empty frames, and
	// raised its event once and never again.
	maxGap := max(5*time.Second, time.Duration(2/config.Rate*float64(time.Second)), 2*round)
	if now.Sub(p.lastObserved) > maxGap {
		p.emptySince = time.Time{}
	}
	p.lastObserved = now
	if !detected {
		if p.emptySince.IsZero() {
			p.emptySince = now
		}
		if now.Sub(p.emptySince) >= config.ClearDuration() {
			p.present = false
		}
		return false
	}
	p.emptySince = time.Time{}
	if p.present || (!p.lastSent.IsZero() && now.Sub(p.lastSent) < config.CooldownDuration()) {
		return false
	}
	p.present, p.lastSent = true, now
	return true
}

func detectionNotification(campaign data.Campaign, source string, detections []inference.Detection) DetectionNotification {
	return DetectionNotification{ID: uuid.NewString(), Event: campaign.Inference.Event, Campaign: campaign.Name, SourceID: source, Model: campaign.Inference.Model, Revision: campaign.Inference.Revision, Count: len(detections), Detections: notificationDetections(detections), OccurredAt: time.Now().UTC().Format(time.RFC3339Nano)}
}

// notificationDetections keeps the five highest-scored detections, which keeps
// a journal entry well under its 4096-byte limit.
func notificationDetections(detections []inference.Detection) []data.NotificationDetection {
	sorted := slices.Clone(detections)
	slices.SortStableFunc(sorted, func(a, b inference.Detection) int { return cmp.Compare(b.Score, a.Score) })
	sorted = sorted[:min(len(sorted), 5)]
	out := make([]data.NotificationDetection, 0, len(sorted))
	for _, detection := range sorted {
		out = append(out, data.NotificationDetection{Label: detection.Label, Score: detection.Score})
	}
	return out
}

func (j *campaignInferenceJob) enqueueNotification(request DetectionNotification) {
	if err := j.owner.service.manager.RecordNotification(request); err != nil {
		j.notificationError(fmt.Errorf("persist notification: %w", err))
		return
	}
	select {
	case j.queue <- request:
	default:
		j.notificationError(errors.New("external notification queue full; notification retained in Wendy Data"))
	}
}

func (j *campaignInferenceJob) notificationError(err error) {
	j.mu.Lock()
	j.status.NotificationError = ""
	if err != nil {
		j.status.NotificationError = err.Error()
	}
	j.mu.Unlock()
	if err != nil {
		j.owner.service.manager.Warnf("campaign %q notification: %v", j.campaign.Name, err)
	}
}

func (j *campaignInferenceJob) notifications(ctx context.Context, queue <-chan DetectionNotification) {
	for {
		select {
		case <-ctx.Done():
			return
		case request := <-queue:
			var err error
		notificationAttempts:
			for attempt := 0; attempt < 3 && ctx.Err() == nil; attempt++ {
				if j.owner.sender == nil {
					err = errors.New("campaign notification delivery is unavailable")
					break
				}
				forward, cancel := context.WithTimeout(ctx, 10*time.Second)
				err = j.owner.sender.Send(forward, j.campaign.Notify.Webhook, request)
				cancel()
				if err == nil {
					break
				}
				// Cloud rejects unauthorized identities and duplicate UUIDs permanently.
				// Retrying those responses cannot deliver this notification.
				if j.campaign.Notify.Webhook == "" {
					switch status.Code(err) {
					case codes.InvalidArgument, codes.Unauthenticated, codes.PermissionDenied,
						codes.FailedPrecondition, codes.AlreadyExists, codes.Unimplemented, codes.DataLoss:
						break notificationAttempts
					}
				}

				if attempt < 2 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Duration(1<<attempt) * time.Second):
					}
				}
			}
			if errors.As(err, new(cloudResponseError)) {
				// Cloud's error text can contain notification content or recipient
				// details. Keep the useful status code in campaign status and logs,
				// after retry classification has consumed the original error.
				// Errors raised on the device before the call say what to fix and
				// are reported as they are.
				err = status.Error(status.Code(err), "Cloud notification delivery failed")
			}
			j.notificationError(err)
		}
	}
}

func (s *DataService) campaignMessage(campaign data.Campaign) (*agentpbv2.DataCampaign, error) {
	return campaignMessage(s.withInferenceStatus(campaign))
}

// withInferenceStatus is the campaign with what its inference is doing now.
func (s *DataService) withInferenceStatus(campaign data.Campaign) data.Campaign {
	eventNotifications := campaign.Notify != nil && campaign.Notify.On == data.NotifyOnEvent
	if campaign.Inference != nil || eventNotifications {
		campaign.InferenceStatus = &data.InferenceStatus{State: "disabled"}
		if !campaign.Inference.IsEnabled() && s.inference != nil && s.inference.inferenceActive(campaign.Name) {
			campaign.InferenceStatus.State = "stopping"
		} else if campaign.Inference.IsEnabled() || eventNotifications {
			if s.inference == nil {
				campaign.InferenceStatus = &data.InferenceStatus{State: "error", Error: "agent campaign runtime is unavailable"}
			} else {
				campaign.InferenceStatus = s.inference.snapshot(campaign.Name, campaign.Revision)
				if campaign.InferenceStatus.State == "stopped" {
					campaign.InferenceStatus.State = "pending"
				}
			}
		}
	}
	// A disarmed campaign runs nothing, so its inference reports exactly that,
	// once its worker has stopped, rather than "pending" for a start that is
	// never coming.
	if campaign.InferenceStatus != nil && campaign.State == data.CampaignStateDisarmed {
		campaign.InferenceStatus = &data.InferenceStatus{State: data.CampaignStateDisarmed}
		if s.inference != nil && s.inference.inferenceActive(campaignJobKey(campaign.Name)) {
			campaign.InferenceStatus.State = "stopping"
		}
	}
	return campaign
}

func (s *DataService) triggerInference(ctx context.Context, campaign data.Campaign, record data.ApplicationRecord) (bool, error) {
	s.deploymentMu.Lock()
	defer s.deploymentMu.Unlock()
	current, err := s.manager.Campaign(campaign.Name)
	if err != nil || current.Revision != campaign.Revision || !current.Inference.IsEnabled() || ctx.Err() != nil {
		return false, err
	}
	// A disarmed campaign's worker is being retired; what it saw last is not
	// a detection anyone asked for any more.
	if current.State != data.CampaignStateArmed {
		return false, nil
	}
	if _, err := s.manager.RecordCampaignApplication(data.CampaignAppID(campaign.Name), record); err != nil {
		return true, err
	}
	if _, active := s.manager.ActiveSession(campaign.Name); active {
		return true, nil
	}
	_, err = s.triggerCampaign(ctx, campaign, "event:"+campaign.Inference.Event, "event:"+campaign.Inference.Event)
	return true, err
}

// notifyEvent routes application events independently of episode capture triggers.
// Native model events use their owning job directly and bypass the global observer.
func (m *campaignInferenceManager) notifyEvent(campaign data.Campaign, record data.ApplicationRecord) {
	if campaign.Notify == nil || campaign.Notify.On != data.NotifyOnEvent || record.Type != "event" || record.Name != campaign.Notify.Event {
		return
	}
	m.mu.Lock()
	job := m.jobs[campaign.Name]
	m.mu.Unlock()
	if job == nil || job.campaign.Revision != campaign.Revision {
		return
	}
	request := DetectionNotification{ID: uuid.NewString(), Event: record.Name, Campaign: campaign.Name, Model: record.Model, OccurredAt: time.Now().UTC().Format(time.RFC3339Nano)}
	job.enqueueNotification(request)
}
