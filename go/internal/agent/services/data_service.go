package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// dataStatusError maps a data-manager error onto a precise gRPC status code.
// An earlier revision collapsed every episode-lookup failure to NotFound,
// which hid malformed requests and genuine I/O or seal failures behind the
// same code. The mapping is:
//
//   - InvalidArgument: the request itself is malformed (bad episode id,
//     out-of-range download offset, malformed or escaping file path).
//   - NotFound: the episode, manifest, or requested file is genuinely absent.
//   - FailedPrecondition: the episode exists but is not currently serviceable
//     (no active episode, a manifest entry that is not a regular file, or a
//     deletion of an episode still in progress or being read).
//   - Internal: everything else, which is an I/O, decode, or seal failure.
//
// Messages are the underlying error text, which is generated agent-side and
// carries no client-supplied secrets or host paths beyond episode-relative
// names.
func dataStatusError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, data.ErrInvalidEpisodeID),
		errors.Is(err, data.ErrInvalidDownloadOffset),
		errors.Is(err, data.ErrInvalidEpisodePath),
		errors.Is(err, data.ErrEpisodePathEscapes),
		errors.Is(err, data.ErrInvalidCampaignName):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, os.ErrNotExist):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, data.ErrNoActiveEpisode),
		errors.Is(err, data.ErrEpisodeEntryNotRegular),
		errors.Is(err, data.ErrEpisodeInProgress),
		errors.Is(err, data.ErrEpisodeBeingRead):
		return status.Error(codes.FailedPrecondition, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

type DataService struct {
	go2          atomic.Pointer[UnitreeService]
	continuous   continuousCampaigns
	inference    *campaignInferenceManager
	video        inferenceVideo
	deploymentMu sync.Mutex
	agentpbv2.UnimplementedDataServiceServer
	manager   *data.Manager
	adapterMu sync.RWMutex
	adapters  []dataCaptureAdapter
	// captureMu guards the maps below and nothing else. It is never held across
	// an adapter start or stop, or across a manager call: serialising every
	// campaign on one device-wide mutex meant a second campaign's trigger waited
	// behind the first campaign's adapter startup (a camera waits up to 20
	// seconds for its first frame) and behind its post-seal drain, and since the
	// episode origin is stamped inside manager.Start, that wait moved the second
	// episode's origin forward to whenever the first campaign finished. Its own
	// triggering record then fell outside its pre-roll window. Start and stop for
	// ONE campaign key are serialised by that key's own mutex instead (see
	// keyLock), which keeps the invariant that a campaign key has at most one
	// episode without coupling campaigns to each other.
	captureMu sync.Mutex
	// Concurrency is keyed per campaign name; data.AdHocEpisodeKey holds the
	// campaign-less episode started through the Start RPC.
	activeCaptures map[string][]runningDataCapture
	autoStopCancel map[string]context.CancelFunc
	// keyLocks holds one pair of locks per campaign key, created on demand. Keys are
	// campaign names plus data.AdHocEpisodeKey, so the map is bounded by the
	// number of deployed campaigns.
	keyLocks map[string]*campaignLocks
	// armingAdapter is the capture adapter that supports pre-roll (the camera
	// adapter). It is kept as a typed handle so the deploy, reconcile, and
	// post-episode paths can arm and disarm campaigns; nil until a video service
	// is registered.
	armingAdapter dataArmingAdapter
	// sourceArming holds the other adapters that keep pre-roll, each with the
	// rule that picks its sources out of a campaign.
	sourceArming []campaignArming
	// adHocDrain is the post-seal drain applied to episodes started through the
	// Start RPC, which carry no campaign to declare one. Campaign episodes take
	// their own value from the plan.
	adHocDrain time.Duration
	// telemetry receives campaign inference metrics. It is set once, before
	// StartCampaignInference; without it nothing is published.
	telemetry TelemetryPublisher
	// Live detections are read independently of episode and notification delivery.
	detections detectionFeed
}

type dataCaptureAdapter interface {
	Discover(context.Context) []data.Source
	Start(context.Context, data.CaptureSession, []data.Source) (runningDataCapture, error)
}

// dataArmingAdapter is the optional pre-roll extension of the capture-adapter
// contract. An adapter that implements it can be Armed for a campaign that
// requests a buffer: it subscribes to its producer as a non-owning consumer and
// keeps a standby ring of the last `buffer` of encoded payload WITHOUT writing
// an episode, so that when the campaign triggers the episode opens BEFORE the
// trigger instant. The armed ring is consumed by the adapter's own Start, which
// finds it by the episode's CaptureSession.CampaignKey. The camera adapter
// implements it, and so does the recorder of the SensorLink sensor topics;
// audio and the ROS 2 topics of apps still begin at the trigger and report
// their achieved offset honestly.
type dataArmingAdapter interface {
	Arm(campaignKey string, buffer time.Duration, selected []data.Source)
	Disarm(campaignKey string)
}

// dataPreRollHoldingAdapter is the optional part of the capture-adapter
// contract for an adapter whose pre-roll ages by the clock. The adapters of an
// episode start one after another, and one of them may take seconds, so an
// adapter that only learned of the trigger in its own Start would by then have
// let go of part of the buffer before it. HoldPreRoll is called for every such
// adapter, with the session whose RequestBootNanos is the trigger, before any
// adapter starts; ReleasePreRoll is called when that episode then fails to
// start. An adapter's own Start ends the hold for what it records.
type dataPreRollHoldingAdapter interface {
	HoldPreRoll(session data.CaptureSession)
	ReleasePreRoll(campaignKey string)
}

// campaignArming is an adapter that keeps pre-roll and the rule that picks,
// out of a campaign, the sources it is armed for.
type campaignArming struct {
	adapter dataArmingAdapter
	sources func(data.Campaign) []data.Source
}

// dataDeployAdvisingAdapter is the optional part of the capture-adapter
// contract for an adapter that knows something of this device a campaign's
// author should hear when the campaign is deployed. The adapter finds its own
// sources, and only when the plan gives it something to say.
type dataDeployAdvisingAdapter interface {
	DeployWarnings(ctx context.Context, campaign data.Campaign) []string
}

// campaignDeployWarningBudget is how long a deploy waits for what the adapters
// say of it.
var campaignDeployWarningBudget = 2 * time.Second

type runningDataCapture interface {
	Stop(context.Context) ([]data.CaptureResult, error)
}

func NewDataService(m *data.Manager) *DataService {
	s := &DataService{manager: m, activeCaptures: make(map[string][]runningDataCapture), autoStopCancel: make(map[string]context.CancelFunc), adHocDrain: data.DefaultSealDrain}
	m.SetSourceProvider(s.discoverAdapterSources)
	m.SetPreRollSources(s.keepsPreRoll)
	m.SetApplicationObserver(s.observeApplicationRecord)
	return s
}

func (s *DataService) addAdapter(adapter dataCaptureAdapter) {
	if adapter == nil {
		return
	}
	s.adapterMu.Lock()
	s.adapters = append(s.adapters, adapter)
	s.adapterMu.Unlock()
}

// SetVideoService enables local V4L2/CSI and registered IP-camera capture,
// including camera pre-roll (the camera adapter can be armed for campaigns that
// request a buffer).
func (s *DataService) SetVideoService(video *VideoService) {
	if video != nil {
		s.video = video
	} else {
		s.video = nil
	}
	adapter := newCameraDataAdapter(video)
	s.addAdapter(adapter)
	if arming, ok := adapter.(dataArmingAdapter); ok {
		s.adapterMu.Lock()
		s.armingAdapter = arming
		s.adapterMu.Unlock()
	}
}

// SetAudioService enables microphone capture, including level-threshold
// fragment sealing.
func (s *DataService) SetAudioService(audioSvc *AudioService) {
	s.addAdapter(newAudioDataAdapter(audioSvc))
}

// SetTelemetryPublisher publishes what each campaign's model achieves against
// its rate as OpenTelemetry metrics (inferenceMetrics). Call it before
// StartCampaignInference.
func (s *DataService) SetTelemetryPublisher(publisher TelemetryPublisher) {
	s.telemetry = publisher
}

// SetROS2Service enables one managed rosbag2 recorder per live RMW graph.
func (s *DataService) SetROS2Service(ros2 *ROS2Service) {
	if ros2 != nil {
		s.addAdapter(newROS2DataAdapter(ros2))
	}
}

// SetSensorBridge enables recording the SensorLink sensor topics in the agent
// itself, with or without a ROS 2 app running, including their pre-roll.
func (s *DataService) SetSensorBridge(bridge *ros2sensor.Bridge) {
	if bridge != nil {
		adapter := newSensorROS2DataAdapter(bridge).(*sensorROS2DataAdapter)
		adapter.pictures.video = func() *VideoService {
			video, _ := s.video.(*VideoService)
			return video
		}
		s.addAdapter(adapter)
		arming := campaignArming{adapter: adapter, sources: sensorBridgeSourcesIn}
		s.adapterMu.Lock()
		s.sourceArming = append(s.sourceArming, arming)
		s.adapterMu.Unlock()
		// The bridge is made after ReconcileArming has run, so the campaigns
		// stored by an earlier run are armed for it here.
		s.reconcileArming([]campaignArming{arming})
	}
}

func (s *DataService) adapterSnapshot() []dataCaptureAdapter {
	s.adapterMu.RLock()
	defer s.adapterMu.RUnlock()
	return append([]dataCaptureAdapter(nil), s.adapters...)
}

func (s *DataService) discoverAdapterSources(ctx context.Context) []data.Source {
	var out []data.Source
	for _, adapter := range s.adapterSnapshot() {
		out = append(out, adapter.Discover(ctx)...)
	}
	return out
}

func (s *DataService) arming() dataArmingAdapter {
	s.adapterMu.RLock()
	defer s.adapterMu.RUnlock()
	return s.armingAdapter
}

// armings lists every adapter that keeps pre-roll: the camera adapter, then
// the others.
func (s *DataService) armings() []campaignArming {
	s.adapterMu.RLock()
	defer s.adapterMu.RUnlock()
	var armings []campaignArming
	if s.armingAdapter != nil {
		armings = append(armings, campaignArming{adapter: s.armingAdapter, sources: s.cameraSourcesFor})
	}
	return append(armings, s.sourceArming...)
}

// keepsPreRoll reports whether an adapter other than the camera's keeps the
// pre-roll of one source of a campaign.
func (s *DataService) keepsPreRoll(source data.CampaignSource) bool {
	s.adapterMu.RLock()
	armings := append([]campaignArming(nil), s.sourceArming...)
	s.adapterMu.RUnlock()
	for _, arming := range armings {
		if len(arming.sources(data.Campaign{Sources: []data.CampaignSource{source}})) > 0 {
			return true
		}
	}
	return false
}

// disarmPreRoll releases whatever pre-roll any adapter keeps for a campaign.
func (s *DataService) disarmPreRoll(name string) {
	for _, arming := range s.armings() {
		arming.adapter.Disarm(name)
	}
}

// ReconcileArming arms every deployed campaign that requests a buffer and names
// at least one source that keeps pre-roll. It is called once at startup, after
// the video service is registered, so campaigns deployed in a previous agent
// lifetime have their pre-roll rings running again before the first trigger.
func (s *DataService) ReconcileArming(context.Context) {
	s.reconcileArming(s.armings())
}

func (s *DataService) reconcileArming(armings []campaignArming) {
	if len(armings) == 0 {
		return
	}
	campaigns, err := s.manager.Campaigns()
	if err != nil {
		s.manager.Warnf("reconciling pre-roll arming: reading campaigns failed; armed campaigns will not pre-roll until redeployed: %v", err)
		return
	}
	for _, campaign := range campaigns {
		s.armCampaignWith(campaign, armings)
	}
}

// armCampaign (re)arms one campaign's sources for pre-roll. It is safe to call
// repeatedly: an adapter's prior ring for the same campaign key is disarmed
// before a fresh one is installed, even when the new plan keeps no ring.
func (s *DataService) armCampaign(campaign data.Campaign) {
	s.armCampaignWith(campaign, s.armings())
}

func (s *DataService) armCampaignWith(campaign data.Campaign, armings []campaignArming) {
	if len(armings) == 0 || campaign.State != data.CampaignStateArmed {
		return
	}
	// A subscription for an old revision can finish after a replacement
	// would have disarmed it. Serialize these jobs per campaign, without
	// making triggers or other campaigns wait for slow camera discovery.
	lock := &s.locksFor(campaign.Name).arming
	lock.Lock()
	defer lock.Unlock()
	// The caller's copy can be stale: an inference worker keeps the plan it
	// started with, and deploy arms off the request path. Arm what is stored
	// now, and only while it is still armed, so a disarm or remove that landed
	// in between is not undone.
	current, err := s.manager.Campaign(campaign.Name)
	if err != nil || current.State != data.CampaignStateArmed {
		return
	}
	buffer := current.BufferDuration()
	var armed []dataArmingAdapter
	for _, arming := range armings {
		var sources []data.Source
		if buffer > 0 {
			sources = arming.sources(current)
		}
		arming.adapter.Disarm(current.Name)
		if len(sources) == 0 {
			continue
		}
		arming.adapter.Arm(current.Name, buffer, sources)
		armed = append(armed, arming.adapter)
	}
	if len(armed) == 0 {
		return
	}
	// A disarm can still land while the rings start. It stores its state
	// before it releases the rings, so either it released these, or reading
	// the state again here finds it and releases them.
	if after, err := s.manager.Campaign(current.Name); err != nil || after.State != data.CampaignStateArmed || after.Revision != current.Revision {
		for _, adapter := range armed {
			adapter.Disarm(current.Name)
		}
	}
}

// rearmByName re-arms the campaign with the given name after its episode has
// finalized, so the next trigger again opens with pre-roll. A missing or
// non-armed campaign simply leaves nothing armed.
func (s *DataService) rearmByName(name string) {
	if name == data.AdHocEpisodeKey || len(s.armings()) == 0 {
		return
	}
	campaign, err := s.manager.Campaign(name)
	if err != nil {
		return
	}
	s.armCampaign(campaign)
}

// cameraSourcesFor resolves a campaign's camera sources to the source objects
// the arming adapter needs (id plus capture policy).
//
// Only the camera selectors are resolved. Resolving the whole plan meant a
// single unrelated selector that did not resolve, a ROS 2 topic whose node has
// not started yet being the ordinary case, returned nothing and disarmed the
// camera ring for the entire campaign, silently: the next trigger opened with no
// pre-roll and nothing anywhere said why.
func (s *DataService) cameraSourcesFor(campaign data.Campaign) []data.Source {
	cameras, err := s.manager.ResolveCampaignCameraSources(campaign)
	if err != nil {
		// An unresolvable CAMERA selector is the one failure that genuinely
		// prevents arming, and it is worth a line: pre-roll silently not
		// happening is indistinguishable from a campaign that never asked for it.
		s.manager.Warnf("campaign %q: camera pre-roll not armed because a camera selector did not resolve; its next trigger will open at the trigger instant: %v", campaign.Name, err)
		return nil
	}
	var out []data.Source
	for _, source := range cameras {
		if _, ok := cameraDeviceID(source.ID); !ok {
			continue
		}
		out = append(out, source)
	}
	return out
}

// sensorBridgeSourcesIn lists the campaign's sources that name a topic the
// sensor bridge publishes, by the topic or by its full identifier. Nothing is
// discovered: a sensor that connects after the campaign is armed is kept from
// its first message on.
func sensorBridgeSourcesIn(campaign data.Campaign) []data.Source {
	var out []data.Source
	for _, requested := range campaign.Sources {
		topic := requested.ROS2
		for _, id := range []string{topic, data.ROS2SourcePrefix + topic} {
			if named, ok := sensorBridgeTopic(id); ok {
				topic = named
			}
		}
		if ros2sensor.IsBridgeTopic(topic) {
			out = append(out, data.Source{ID: sensorBridgeSourceID(topic), Kind: "ros2", Capture: requested.Capture})
		}
	}
	return out
}

// deviceDeployWarnings is what the capture adapters say of the campaign on
// this device, or nothing when they do not answer within
// campaignDeployWarningBudget: a camera listing or a GStreamer element listing
// that hangs costs the deploy its warnings and no more.
func (s *DataService) deviceDeployWarnings(ctx context.Context, campaign data.Campaign) []string {
	var advising []dataDeployAdvisingAdapter
	for _, adapter := range s.adapterSnapshot() {
		if adapter, ok := adapter.(dataDeployAdvisingAdapter); ok {
			advising = append(advising, adapter)
		}
	}
	if len(advising) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, campaignDeployWarningBudget)
	defer cancel()
	warnings, _ := withinBudget(ctx, func() []string {
		var warnings []string
		for _, adapter := range advising {
			warnings = append(warnings, adapter.DeployWarnings(ctx, campaign)...)
		}
		return warnings
	})
	return warnings
}

func (s *DataService) Sources(ctx context.Context, _ *agentpbv2.DataSourcesRequest) (*agentpbv2.DataSourcesResponse, error) {
	r := &agentpbv2.DataSourcesResponse{}
	for _, source := range s.manager.Sources(ctx) {
		// Every source carries a name, so a client can tell this agent from one
		// that predates the field by its absence alone; an adapter that has
		// nothing better is named by its ID.
		name := source.Name
		if name == "" {
			name = source.ID
		}
		reason := ""
		if !source.Healthy {
			reason = source.UnusableReason
		}
		r.Sources = append(r.Sources, &agentpbv2.DataSource{Id: source.ID, Kind: source.Kind, ClockDomain: source.ClockDomain, Healthy: source.Healthy, Detail: source.Detail, Name: name, UnusableReason: reason})
	}
	return r, nil
}

func (s *DataService) Start(ctx context.Context, req *agentpbv2.DataStartRequest) (*agentpbv2.DataEpisode, error) {
	if req.GetRequireUtcUncertaintyNanos() < 0 {
		return nil, status.Error(codes.InvalidArgument, "require_utc_uncertainty_nanos must be non-negative")
	}
	cal := map[string][]byte{}
	for _, c := range req.GetCalibrations() {
		cal[c.GetSource()] = c.GetContents()
	}
	return s.startCapture(ctx, data.StartOptions{Name: req.GetName(), Sources: req.GetSources(), ExcludeSources: req.GetExcludeSources(), RequireUTCUncertainty: time.Duration(req.GetRequireUtcUncertaintyNanos()), Calibrations: cal, DrainDuration: s.adHocDrain, CollectorVersion: version.Version})
}

type campaignLocks struct {
	capture sync.Mutex
	arming  sync.Mutex
}

func (s *DataService) locksFor(key string) *campaignLocks {
	s.captureMu.Lock()
	defer s.captureMu.Unlock()
	if s.keyLocks == nil {
		s.keyLocks = make(map[string]*campaignLocks)
	}
	lock := s.keyLocks[key]
	if lock == nil {
		lock = &campaignLocks{}
		s.keyLocks[key] = lock
	}
	return lock
}

// keyLock returns the mutex that serialises start and stop for one campaign
// key, creating it on first use.
func (s *DataService) keyLock(key string) *sync.Mutex {
	return &s.locksFor(key).capture
}

func (s *DataService) startCapture(ctx context.Context, opts data.StartOptions) (*agentpbv2.DataEpisode, error) {
	key := opts.Trigger.CampaignName
	lock := s.keyLock(key)
	lock.Lock()
	defer lock.Unlock()
	// Read under the key's lock, which disarm and remove also take, so a
	// trigger already on its way when one of them returned cannot open an
	// episode after it.
	if key != data.AdHocEpisodeKey {
		if err := s.requireArmedRevision(key, opts.Trigger.CampaignRevision); err != nil {
			return nil, err
		}
	}
	m, err := s.manager.StartContext(ctx, opts)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	session, ok := s.manager.ActiveSession(key)
	if !ok {
		return nil, status.Error(codes.Internal, "episode session disappeared during capture startup")
	}
	session.ContinueOnSourceError = opts.ContinuousCampaign
	session.OmitSilentAudio = opts.ContinuousCampaign
	selected := make([]data.Source, 0, len(m.Sources))
	for _, stats := range m.Sources {
		if stats.DropAccounting != data.DropAccountingSourceAbsent {
			selected = append(selected, stats.Source)
		}
	}
	adapters := s.adapterSnapshot()
	var holding []dataPreRollHoldingAdapter
	for _, adapter := range adapters {
		if adapter, ok := adapter.(dataPreRollHoldingAdapter); ok {
			adapter.HoldPreRoll(session)
			holding = append(holding, adapter)
		}
	}
	var captures []runningDataCapture
	for _, adapter := range adapters {
		capture, startErr := adapter.Start(ctx, session, selected)
		if startErr == nil {
			if capture != nil {
				captures = append(captures, capture)
			}
			continue
		}
		for _, adapter := range holding {
			adapter.ReleasePreRoll(key)
		}
		var results []data.CaptureResult
		for i := len(captures) - 1; i >= 0; i-- {
			r, _ := captures[i].Stop(context.Background())
			results = append(results, r...)
		}
		if applyErr := s.manager.ApplyCaptureResults(key, results); applyErr != nil {
			s.manager.Warnf("recording capture results for episode key %q after a failed adapter start: %v", key, applyErr)
		}
		// The drain is skipped only when NOTHING captured. The campaign key's
		// mutex has been held since the top of this function, so a drain taken
		// here is charged to every later start and stop of the same campaign:
		// with the default two second drain a Start whose adapter errors took
		// two seconds to return FailedPrecondition, and with capture.drain: 30s
		// a flapping camera stalled that campaign for thirty seconds per
		// attempt. That reasoning only holds while no adapter ever ran. Once an
		// earlier adapter started, samples reached the episode and an
		// application may have read one, so a record about this episode can be
		// outstanding and the drain has to be served.
		if len(captures) == 0 {
			_, _ = s.manager.InterruptWithoutDrain(key, "capture_adapter_start_failed")
		} else {
			_, _ = s.manager.Interrupt(key, "capture_adapter_start_failed")
		}
		return nil, status.Error(codes.FailedPrecondition, fmt.Sprintf("starting capture adapter: %v", startErr))
	}
	s.captureMu.Lock()
	s.activeCaptures[key] = captures
	s.captureMu.Unlock()
	return manifestEpisode(m), nil
}

func (s *DataService) Stop(ctx context.Context, _ *agentpbv2.DataStopRequest) (*agentpbv2.DataEpisode, error) {
	// The Stop RPC names no episode. Prefer the ad-hoc episode; otherwise stop
	// the single active campaign episode, and refuse when that is ambiguous.
	keys := s.manager.ActiveEpisodeKeys()
	key := data.AdHocEpisodeKey
	adHoc := false
	for _, active := range keys {
		adHoc = adHoc || active == data.AdHocEpisodeKey
	}
	if !adHoc {
		if len(keys) > 1 {
			return nil, status.Error(codes.FailedPrecondition, "multiple campaign episodes are active; wait for their after_trigger windows or trigger-specific tooling to finish them")
		}
		if len(keys) == 1 {
			key = keys[0]
		}
	}
	return s.stopCapture(ctx, key)
}

func (s *DataService) stopCapture(ctx context.Context, key string) (*agentpbv2.DataEpisode, error) {
	lock := s.keyLock(key)
	lock.Lock()
	defer lock.Unlock()
	return s.stopCaptureLocked(ctx, key)
}

// stopCaptureIfCurrent finalizes the episode keyed by key only while the
// given episode is still the active one. The check runs under the campaign
// key's mutex so a stale auto-stop timer that raced a manual stop plus an
// immediate re-trigger cannot finalize the campaign's new episode.
func (s *DataService) stopCaptureIfCurrent(ctx context.Context, key, episodeID string) {
	lock := s.keyLock(key)
	lock.Lock()
	defer lock.Unlock()
	session, ok := s.manager.ActiveSession(key)
	if !ok || session.ID != episodeID {
		return
	}
	_, _ = s.stopCaptureLocked(ctx, key)
}

// stopCaptureLocked finalizes the episode for key. The caller holds that key's
// mutex; captureMu is taken only around the map reads and writes.
func (s *DataService) stopCaptureLocked(ctx context.Context, key string) (*agentpbv2.DataEpisode, error) {
	defer s.continuous.segmentEnded(key)
	return s.finishCapture(ctx, key, nil)
}

// The caller holds the campaign lock until ready, or until return when ready
// is nil or not called. No capture maps or adapters are touched after ready.
func (s *DataService) finishCapture(ctx context.Context, key string, ready func()) (*agentpbv2.DataEpisode, error) {
	s.captureMu.Lock()
	if cancel := s.autoStopCancel[key]; cancel != nil {
		cancel()
		delete(s.autoStopCancel, key)
	}
	captures := s.activeCaptures[key]
	delete(s.activeCaptures, key)
	s.captureMu.Unlock()
	var results []data.CaptureResult
	var captureErrs []error
	for i := len(captures) - 1; i >= 0; i-- {
		r, err := captures[i].Stop(ctx)
		results = append(results, r...)
		if err != nil {
			captureErrs = append(captureErrs, err)
		}
	}
	// The episode's camera pre-roll ring (if any) was consumed at trigger. Re-arm
	// the campaign the moment its adapters have released the camera, BEFORE the
	// seal and its post-seal drain: re-arming afterwards left the ring empty for
	// the whole drain, so a trigger that landed inside the drain window opened an
	// episode with no camera pre-roll at all. Armed here, the drain doubles as
	// the next episode's pre-roll window. Arming subscribes to camera hubs, so it
	// still runs off this path.
	if key != data.AdHocEpisodeKey {
		go s.rearmByName(key)
	}
	if len(results) > 0 {
		// A manifest sealed without its per-source capture results reports an
		// episode as complete while silently omitting what each source
		// actually produced, so the failure is surfaced rather than dropped.
		if applyErr := s.manager.ApplyCaptureResults(key, results); applyErr != nil {
			s.manager.Warnf("recording capture results into episode key %q failed; its manifest will omit per-source capture counters: %v", key, applyErr)
		}
	}
	var m data.Manifest
	var err error
	if len(captureErrs) > 0 {
		m, err = s.manager.Interrupt(key, "capture_adapter_failed")
	} else {
		m, err = s.manager.StopForRotation(key, ready)
	}
	if errors.Is(err, data.ErrNoActiveEpisode) {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return manifestEpisode(m), nil
}

func campaignMessage(campaign data.Campaign) (*agentpbv2.DataCampaign, error) {
	campaign.Go2Binding = nil
	b, err := json.MarshalIndent(campaign, "", "  ")
	if err != nil {
		return nil, err
	}
	return &agentpbv2.DataCampaign{Name: campaign.Name, Fleet: campaign.Fleet, State: campaign.State, Revision: campaign.Revision, DeployedUnixNanos: campaign.DeployedUnixNanos, PlanJson: append(b, '\n'), Warnings: campaign.Warnings}, nil
}

func (s *DataService) CampaignDeploy(ctx context.Context, req *agentpbv2.DataCampaignDeployRequest) (*agentpbv2.DataCampaign, error) {
	campaign, reported, err := s.storeAndArmCampaign(ctx, req)
	if err != nil {
		return nil, err
	}
	// Asked once the plan is stored and its arming started, and without the
	// deploy lock, so a device that is slow to answer holds up neither. Said to
	// this deploy only, not stored with the plan: it holds for the cameras
	// plugged in now.
	if !campaign.Go2LiveOnly {
		reported.Warnings = append(reported.Warnings, s.deviceDeployWarnings(ctx, campaign)...)
	}
	message, err := campaignMessage(reported)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return message, nil
}

// storeAndArmCampaign stores the plan and starts what an armed campaign runs.
// reported is the stored campaign as the deploy answers with it, with the
// inference status it had before the deploy woke the inference.
func (s *DataService) storeAndArmCampaign(ctx context.Context, req *agentpbv2.DataCampaignDeployRequest) (campaign, reported data.Campaign, err error) {
	s.deploymentMu.Lock()
	defer s.deploymentMu.Unlock()
	parsed, parseErr := data.ParseCampaign(req.GetCampaignYaml())
	if parseErr != nil {
		return data.Campaign{}, data.Campaign{}, status.Error(codes.InvalidArgument, parseErr.Error())
	}
	if parsed.Inference.IsEnabled() && (s.inference == nil || s.video == nil) {
		return data.Campaign{}, data.Campaign{}, status.Error(codes.FailedPrecondition, "agent campaign inference runtime is unavailable")
	}

	if parsed.Notify != nil && parsed.Notify.On == data.NotifyOnEvent && s.inference == nil {
		return data.Campaign{}, data.Campaign{}, status.Error(codes.FailedPrecondition, "agent campaign notification runtime is unavailable")
	}

	var binding *data.Go2Binding
	if parsed.Go2LiveOnly {
		binding, err = s.approveGo2Campaign(ctx, parsed)
		if err != nil {
			return data.Campaign{}, data.Campaign{}, err
		}
	}
	campaign, err = s.manager.DeployBoundCampaign(req.GetCampaignYaml(), binding)
	if err != nil {
		return data.Campaign{}, data.Campaign{}, status.Error(codes.InvalidArgument, err.Error())
	}
	s.reconcileContinuousCampaign(campaign.Name)
	reported = s.withInferenceStatus(campaign)
	// Arm the campaign's camera sources for pre-roll so the very first trigger
	// opens BEFORE the trigger instant. Arming subscribes to camera hubs, so it
	// runs off the request path.
	go s.armCampaign(campaign)
	if s.inference != nil {
		select {
		case s.inference.wake <- struct{}{}:
		default:
		}
	}
	return campaign, reported, nil
}

func (s *DataService) Campaigns(ctx context.Context, _ *agentpbv2.DataCampaignsRequest) (*agentpbv2.DataCampaignsResponse, error) {
	campaigns, err := s.manager.Campaigns()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	response := &agentpbv2.DataCampaignsResponse{}
	for _, campaign := range campaigns {
		if err := s.campaignAccess(ctx, campaign, false); err != nil {
			continue
		}
		campaign = s.withInferenceStatus(campaign)
		if campaign.InferenceStatus != nil {
			// Masks are fetched when inspecting a single campaign.
			campaign.InferenceStatus.LatestLabels = nil
		}
		message, err := campaignMessage(campaign)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		response.Campaigns = append(response.Campaigns, message)
	}
	return response, nil
}

func (s *DataService) CampaignInspect(ctx context.Context, req *agentpbv2.DataCampaignInspectRequest) (*agentpbv2.DataCampaign, error) {
	campaign, err := s.manager.Campaign(req.GetName())
	if err != nil {
		return nil, dataStatusError(err)
	}
	if err := s.campaignAccess(ctx, campaign, false); err != nil {
		return nil, err
	}
	message, err := s.campaignMessage(campaign)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return message, nil
}

func (s *DataService) CampaignTrigger(ctx context.Context, req *agentpbv2.DataCampaignTriggerRequest) (*agentpbv2.DataEpisode, error) {
	campaign, err := s.manager.Campaign(req.GetName())
	if err != nil {
		return nil, dataStatusError(err)
	}
	if campaign.State == data.CampaignStateDisarmed {
		return nil, campaignDisarmedError(campaign.Name)
	}
	if campaign.Capture.Mode == data.CaptureModeContinuous {
		return nil, status.Error(codes.FailedPrecondition, "continuous campaigns record automatically while armed")
	}
	reason := strings.TrimSpace(req.GetReason())
	if reason == "" {
		reason = "manual"
	}
	return s.triggerCampaign(ctx, campaign, reason, "manual")
}

func (s *DataService) triggerCampaign(ctx context.Context, campaign data.Campaign, reason, expression string) (*agentpbv2.DataEpisode, error) {
	if campaign.Go2LiveOnly {
		return nil, status.Error(codes.FailedPrecondition, "Go2 live detection never creates episodes")
	}
	// Degrading, not aborting: a ROS 2 topic that nobody publishes at the moment
	// of the trigger costs the episode that source, not the camera, the telemetry
	// and the application records of the event that fired it. The unresolved
	// selectors are carried into the manifest as absent sources.
	resolving := time.Now()
	sources, topics, captures, unresolved, err := s.manager.ResolveCampaignSourcesDegrading(ctx, campaign)
	resolution := time.Since(resolving)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	for _, source := range unresolved {
		s.manager.Warnf("campaign %q: source %s did not resolve at trigger; the episode records its other sources and marks this one absent in the manifest: %s", campaign.Name, source.ID, source.Detail)
	}
	privacy := make([]data.PrivacyTransformation, 0, len(campaign.Privacy))
	for _, transform := range campaign.Privacy {
		privacy = append(privacy, data.PrivacyTransformation{Name: transform.Name, Revision: transform.Revision, State: "planned_not_applied"})
	}
	calibrationRevisions := map[string]string{}
	for _, source := range campaign.Sources {
		if source.Calibration == "" {
			continue
		}
		identity := source.Camera
		if identity == "" {
			identity = source.ROS2
		}
		if identity == "" && source.Telemetry {
			identity = "telemetry"
		}
		calibrationRevisions[identity] = source.Calibration
	}
	notify := campaign.Notify
	if notify != nil && (notify.On == data.NotifyOnDetection || notify.On == data.NotifyOnEvent) {
		notify = nil
	}
	models := map[string]string{}
	for name, version := range campaign.Models {
		models[name] = version
	}
	if campaign.Inference != nil {
		models[campaign.Inference.Model] = campaign.Inference.Revision
	}
	episode, err := s.startCapture(ctx, data.StartOptions{
		ContinuousCampaign:   campaign.Capture.Mode == data.CaptureModeContinuous,
		SourceResolution:     resolution,
		Name:                 campaign.Name,
		Sources:              sources,
		SourceCaptures:       captures,
		PreRollDuration:      campaign.BufferDuration(),
		DrainDuration:        campaign.DrainDuration(),
		Trigger:              data.EpisodeTrigger{Reason: reason, CampaignName: campaign.Name, CampaignRevision: campaign.Revision, Expression: expression, Notify: notify},
		UnresolvedSources:    unresolved,
		CollectorVersion:     version.Version,
		ModelVersions:        models,
		RequestedTopics:      topics,
		CalibrationRevisions: calibrationRevisions,
		Privacy:              privacy,
		Upload:               data.WorkflowState{State: "pending", Destination: campaign.Upload.Destination},
		Labeling:             data.WorkflowState{State: "unlabeled", Destination: campaign.Export.Annotation},
	})
	if err != nil {
		return nil, err
	}
	if campaign.Capture.Mode == data.CaptureModeContinuous && reason == "continuous" {
		s.scheduleStop(campaign.Name, episode.GetId(), campaign.AfterTriggerDuration(), func() {
			s.rotateIfCurrent(campaign.Name, campaign.Revision, episode.GetId())
		})
	} else {
		s.scheduleAutoStop(campaign.Name, episode.GetId(), campaign.AfterTriggerDuration())
	}
	return episode, nil
}

func (s *DataService) scheduleAutoStop(key, episodeID string, after time.Duration) {
	s.scheduleStop(key, episodeID, after, func() {
		s.stopCaptureIfCurrent(context.Background(), key, episodeID)
	})
}

// A trigger can be delayed after startCapture releases the campaign lock. Do
// not let that stale trigger replace the timer belonging to a newer episode.
func (s *DataService) scheduleStop(key, episodeID string, after time.Duration, stop func()) {
	lock := s.keyLock(key)
	lock.Lock()
	defer lock.Unlock()
	session, ok := s.manager.ActiveSession(key)
	if !ok || session.ID != episodeID {
		return
	}
	timerContext, cancel := context.WithCancel(context.Background())
	s.captureMu.Lock()
	if previous := s.autoStopCancel[key]; previous != nil {
		previous()
	}
	s.autoStopCancel[key] = cancel
	s.captureMu.Unlock()
	go func() {
		timer := time.NewTimer(after)
		defer timer.Stop()
		select {
		case <-timerContext.Done():
			return
		case <-timer.C:
			stop()
		}
	}()
}

func (s *DataService) observeApplicationRecord(_ string, record data.ApplicationRecord) {
	// Triggers are dropped only for campaigns that are still CAPTURING; other
	// campaigns (and ad-hoc recordings) capture independently. A campaign whose
	// previous episode is inside its post-seal drain is not capturing, and
	// ActiveEpisodeKeys no longer names it, so a record that matches during the
	// drain starts the next episode instead of being dropped. That episode
	// still has to wait for the campaign key's mutex, which the stopping episode
	// holds until its drain ends, so it begins up to one capture.drain late
	// rather than not at all -- documented for operators in the data command
	// reference. Other campaigns are unaffected: the mutex is per key.
	activeKeys := map[string]bool{}
	for _, key := range s.manager.ActiveEpisodeKeys() {
		activeKeys[key] = true
	}
	campaigns, err := s.manager.Campaigns()
	if err != nil {
		// Without the campaign list no armed trigger can fire, which is
		// indistinguishable from "no record matched" unless it is said.
		s.manager.Warnf("reading campaigns to evaluate triggers failed; no campaign can fire until this clears: %v", err)
		return
	}
	for _, campaign := range campaigns {
		if campaign.State != "armed" {
			continue
		}
		if s.inference != nil {
			s.inference.notifyEvent(campaign, record)
		}
		if activeKeys[campaign.Name] {
			continue
		}
		reason, expression, matched := campaign.Match(record)
		if !matched {
			continue
		}
		campaign := campaign
		go func() {
			if _, triggerErr := s.triggerCampaign(context.Background(), campaign, reason, expression); triggerErr != nil {
				// An armed campaign that matched but could not start an
				// episode must not look the same as one that never matched.
				s.manager.Warnf("campaign %q matched %s but starting its episode failed: %v", campaign.Name, reason, triggerErr)
			}
		}()
	}
}

func (s *DataService) Status(context.Context, *agentpbv2.DataStatusRequest) (*agentpbv2.DataStatusResponse, error) {
	r := &agentpbv2.DataStatusResponse{ReportsInProgress: true}
	active, open := s.manager.StatusAndInProgress()
	for _, e := range open {
		r.InProgress = append(r.InProgress, inProgressEpisode(e))
	}
	if active != nil {
		r.Active = manifestEpisode(*active)
	}
	return r, nil
}

func (s *DataService) Episodes(_ context.Context, req *agentpbv2.DataEpisodesRequest) (*agentpbv2.DataEpisodesResponse, error) {
	// In-progress episodes are read before the store. An episode that finishes
	// its seal in between is then in both lists, and is dropped from the
	// in-progress one below; read the other way round, it would be in neither.
	open := s.manager.InProgress()
	list, err := s.manager.List()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	r := &agentpbv2.DataEpisodesResponse{ReportsInProgress: true}
	finalized := make(map[string]bool, len(list))
	for _, e := range list {
		r.Episodes = append(r.Episodes, infoEpisode(e, req.GetIncludeMedia()))
		finalized[e.ID] = true
	}
	for _, e := range open {
		if !finalized[e.ID] {
			r.InProgress = append(r.InProgress, inProgressEpisode(e))
		}
	}
	return r, nil
}

func (s *DataService) Inspect(_ context.Context, req *agentpbv2.DataInspectRequest) (*agentpbv2.DataInspectResponse, error) {
	m, failures, err := s.manager.Inspect(req.GetEpisode(), req.GetVerify())
	if err != nil {
		return nil, dataStatusError(err)
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &agentpbv2.DataInspectResponse{ManifestJson: append(b, '\n'), VerificationErrors: failures}, nil
}

// DeleteEpisode permanently removes one finalized episode; see
// data.Manager.DeleteEpisode for what it refuses and why.
func (s *DataService) DeleteEpisode(_ context.Context, req *agentpbv2.DataDeleteEpisodeRequest) (*agentpbv2.DataDeleteEpisodeResponse, error) {
	m, err := s.manager.DeleteEpisode(req.GetEpisode())
	if err != nil {
		return nil, dataStatusError(err)
	}
	episode := manifestEpisode(m)
	for _, f := range m.Files {
		episode.SizeBytes += f.Size
	}
	return &agentpbv2.DataDeleteEpisodeResponse{Episode: episode, UploadState: m.Upload.State}, nil
}

func (s *DataService) Download(req *agentpbv2.DataDownloadRequest, stream agentpbv2.DataService_DownloadServer) error {
	s.manager.BeginDownload(req.GetEpisode())
	defer s.manager.EndDownload(req.GetEpisode())
	f, meta, err := s.manager.OpenFile(req.GetEpisode(), req.GetPath(), req.GetOffset())
	if err != nil {
		return dataStatusError(err)
	}
	defer f.Close()
	buf := make([]byte, 256*1024)
	offset := req.GetOffset()
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			if err := stream.Send(&agentpbv2.DataDownloadChunk{Path: meta.Path, Offset: offset, Data: buf[:n], Size: meta.Size, Sha256: meta.SHA256}); err != nil {
				return err
			}
			offset += int64(n)
		}
		if readErr == io.EOF {
			return stream.Send(&agentpbv2.DataDownloadChunk{Path: meta.Path, Offset: offset, Size: meta.Size, Sha256: meta.SHA256, Eof: true})
		}
		if readErr != nil {
			return status.Error(codes.Internal, readErr.Error())
		}
	}
}

func manifestEpisode(m data.Manifest) *agentpbv2.DataEpisode {
	return &agentpbv2.DataEpisode{Id: m.ID, Name: m.Name, State: m.State, StartedUnixNanos: m.StartedUnixNanos, BootId: m.BootID}
}
func infoEpisode(e data.EpisodeInfo, includeMedia bool) *agentpbv2.DataEpisode {
	var media *agentpbv2.DataEpisodeMedia
	if includeMedia {
		media = &agentpbv2.DataEpisodeMedia{}
		for _, f := range e.MediaFiles {
			media.Files = append(media.Files, &agentpbv2.DataEpisodeFileMedia{Path: f.Path, MediaType: f.MediaType})
		}
	}
	return &agentpbv2.DataEpisode{Id: e.ID, Name: e.Name, State: e.State, StartedUnixNanos: e.StartedUnixNanos, SizeBytes: e.SizeBytes, BootId: e.BootID, Media: media}
}
func inProgressEpisode(e data.InProgressEpisode) *agentpbv2.DataEpisode {
	return &agentpbv2.DataEpisode{Id: e.ID, Name: e.Name, State: e.State, StartedUnixNanos: e.StartedUnixNanos, SizeBytes: e.SizeBytes, BootId: e.BootID,
		TriggerReason: e.TriggerReason, CampaignName: e.CampaignName, Sources: e.Sources, DurationNanos: e.Duration.Nanoseconds()}
}
