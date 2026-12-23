package data

import (
	"bytes"
	"errors"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// Only continuous recordings that also collect application records receive
// this link. The capture goroutine never takes locks or waits on an app.
type audioSubscriptionSlot struct {
	atomic.Pointer[RecordingAudioGrant]
}
type recordedAudioSession struct {
	slot     *audioSubscriptionSlot
	revision string
	sources  []string
	stopped  <-chan struct{}
}

func (m *Manager) recordingAudioSession(a *activeEpisode) *recordedAudioSession {
	if !a.continuous || !a.capturesApplications || a.key == AdHocEpisodeKey ||
		a.manifest.Trigger.Reason != "continuous" || a.manifest.Trigger.CampaignName != a.key {
		return nil
	}
	var ids []string
	for _, stats := range a.manifest.Sources {
		if stats.Source.Kind == "audio" && stats.DropAccounting != DropAccountingSourceAbsent && stats.Source.Capture.EffectiveMode() == "continuous" {
			ids = append(ids, stats.Source.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return &recordedAudioSession{slot: &m.recordedAudio, revision: a.manifest.Trigger.CampaignRevision, sources: ids, stopped: a.done}
}

type RecordingAudioGrant struct {
	manager            *Manager
	campaign, revision string
	sources            map[string]*microphoneSubscription
	done               chan struct{}
}

type microphoneSubscription struct {
	reader    atomic.Pointer[RecordingAudioReader]
	mu        sync.Mutex
	delivered [32]audioInterval // recent contiguous spans, including the previous episode
}
type audioInterval struct {
	episode, boot       string
	first, end, samples int64
}

func (m *Manager) GrantRecordingAudio(appID, service string, grants []appconfig.Entitlement) (*RecordingAudioGrant, error) {
	config, err := appconfig.RecordingAudioGrant(appID, service, grants)
	if err != nil || config == nil {
		return nil, errors.New("invalid recording-audio permission")
	}
	grant := &RecordingAudioGrant{
		manager: m, campaign: config.Campaign, revision: config.Revision,
		sources: make(map[string]*microphoneSubscription), done: make(chan struct{}),
	}
	for _, id := range config.Allowlist {
		grant.sources[id] = new(microphoneSubscription)
	}
	if !m.recordedAudio.CompareAndSwap(nil, grant) {
		return nil, errors.New("recording-audio permission already in use")
	}
	return grant, nil
}

func (g *RecordingAudioGrant) Matches(scope *appconfig.Entitlement) bool {
	if g == nil || scope.Campaign != g.campaign || scope.Revision != g.revision || len(scope.Allowlist) != len(g.sources) {
		return false
	}
	for _, id := range scope.Allowlist {
		if g.sources[id] == nil {
			return false
		}
	}
	return true
}

func (g *RecordingAudioGrant) Close() {
	if g == nil {
		return
	}
	g.manager.mu.Lock()
	defer g.manager.mu.Unlock()
	if g.manager.recordedAudio.CompareAndSwap(g, nil) {
		close(g.done)
	}
}

type RecordedAudioFrame struct {
	Version        int    `json:"version"`
	State          string `json:"state"`
	SourceID       string `json:"source_id"`
	EpisodeID      string `json:"episode_id"`
	BootID         string `json:"boot_id"`
	StartBootNanos int64  `json:"start_boottime_nanos"`
	EpisodeNanos   int64  `json:"episode_nanos"`
	SampleRate     int    `json:"sample_rate"`
	Channels       int    `json:"channels"`
	ByteSize       int    `json:"byte_size"`
	Dropped        uint64 `json:"dropped"`
	PCM            []byte `json:"-"`
}

type RecordingAudioReader struct {
	source  *microphoneSubscription
	started bool // owned by the socket writer
	dropped atomic.Uint64
	frames  chan RecordedAudioFrame
	Done    <-chan struct{}
}

func (g *RecordingAudioGrant) Subscribe(campaign, revision, sourceID string) (*RecordingAudioReader, error) {
	source := g.sources[sourceID]
	if g.manager.recordedAudio.Load() != g || campaign != g.campaign || revision != g.revision || source == nil {
		return nil, errors.New("recording-audio source unavailable")
	}
	reader := &RecordingAudioReader{source: source, frames: make(chan RecordedAudioFrame, 16), Done: g.done}
	if !source.reader.CompareAndSwap(nil, reader) {
		return nil, errors.New("recording-audio source already open")
	}
	return reader, nil
}

func (r *RecordingAudioReader) Close()                            { r.source.reader.CompareAndSwap(r, nil) }
func (r *RecordingAudioReader) Frames() <-chan RecordedAudioFrame { return r.frames }

// PublishRecordedAudio receives exactly the PCM appended to a continuous WAV
// timeline, including segments stored as silence. The buffer belongs to the
// recorder and will be reused on the next read.
func (s CaptureSession) PublishRecordedAudio(id string, start int64, pcm []byte) {
	if s.recordedAudio == nil {
		return
	}
	g := s.recordedAudio.slot.Load()
	if g == nil || g.campaign != s.CampaignKey || g.revision != s.recordedAudio.revision ||
		s.BootID == "" || s.BootID == "unavailable" || s.ID == "" || start <= 0 || start < s.RequestBootNanos ||
		len(pcm) == 0 || len(pcm) > 9600 || len(pcm)%2 != 0 {
		return
	}
	source := g.sources[id]
	if source == nil || !slices.Contains(s.recordedAudio.sources, id) {
		return
	}
	select {
	case <-s.recordedAudio.stopped:
		return
	default:
	}
	reader := source.reader.Load()
	if reader == nil {
		return
	}
	if len(reader.frames) == cap(reader.frames) {
		reader.dropped.Add(1)
		return
	}
	frame := RecordedAudioFrame{
		Version: 1, State: "pcm", SourceID: id, EpisodeID: s.ID, BootID: s.BootID,
		StartBootNanos: start, EpisodeNanos: start - s.RequestBootNanos,
		SampleRate: 48000, Channels: 1, ByteSize: len(pcm), PCM: bytes.Clone(pcm), Dropped: reader.dropped.Swap(0),
	}
	select {
	case reader.frames <- frame:
	default:
		reader.dropped.Add(frame.Dropped + 1)
	}
}

// Delivered is called by the socket writer only after the PCM has been sent.
// Keep enough timing evidence for late inference without retaining any audio.
func (r *RecordingAudioReader) Delivered(f RecordedAudioFrame) {
	s := r.source
	s.mu.Lock()
	defer s.mu.Unlock()
	span := &s.delivered[0]
	// Match the client's continuous sample clock. Re-estimating the pipeline
	// delay at a WAV boundary can move the next header by a few milliseconds.
	delta := f.StartBootNanos - span.end
	if !r.started || span.episode != f.EpisodeID || span.boot != f.BootID || f.Dropped > 0 || delta > 48_000_000 || delta < -48_000_000 {
		copy(s.delivered[1:], s.delivered[:])
		*span = audioInterval{episode: f.EpisodeID, boot: f.BootID, first: f.StartBootNanos}
		r.started = true
	}
	span.samples += int64(f.ByteSize) / 2
	span.end = span.first + span.samples*1_000_000_000/48000
}

func (s *microphoneSubscription) received(episode, boot string, start, duration int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, span := range s.delivered {
		if span.episode == episode && span.boot == boot && start >= span.first && start < span.end && start+duration <= span.end+1_000_000 {
			return true
		}
	}
	return false
}
