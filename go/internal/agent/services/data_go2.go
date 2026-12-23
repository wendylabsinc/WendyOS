package services

import (
	"context"
	"errors"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/inference"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SetGo2Presence attaches the restored pairings. No robot is advertised as
// a general camera: camera wildcards, app subscriptions and ad hoc captures
// must never acquire a Go2 as a side effect of enabling presence.
func (s *DataService) SetGo2Presence(pairing *UnitreeService) {
	s.go2.Store(pairing)
	if s.inference != nil {
		s.inference.wakeNow()
	}
}

func (s *DataService) approveGo2Campaign(ctx context.Context, c data.Campaign) (*data.Go2Binding, error) {
	plans, err := s.manager.Campaigns()
	if err != nil {
		return nil, dataStatusError(err)
	}
	p := s.go2.Load()
	if p == nil || !p.opMu.TryLock() {
		return nil, status.Error(codes.Unavailable, "Go2 pairing service unavailable")
	}
	defer p.opMu.Unlock()
	if err := p.authorize(ctx); err != nil {
		return nil, err
	}
	p.mu.RLock()
	session := p.sessions[c.Go2Serial()]
	p.mu.RUnlock()
	if session == nil || session.pairedAt.IsZero() || !p.owner.Matches(p.owner) {
		return nil, status.Error(codes.FailedPrecondition, "pair this Go2 before enabling presence")
	}
	for _, other := range plans {
		if other.Go2Serial() == c.Go2Serial() && other.Name != c.Name {
			return nil, status.Error(codes.AlreadyExists, "this Go2 already has a presence campaign")
		}
	}
	return &data.Go2Binding{PairedAtUnixNanos: session.pairedAt.UnixNano(), OrgID: p.owner.OrgID, TenantUUID: p.owner.TenantUUID, Local: p.owner.Local}, nil
}

func (s *DataService) campaignAccess(ctx context.Context, c data.Campaign, requirePairing bool) error {
	if !c.Go2LiveOnly {
		return nil
	}
	p := s.go2.Load()
	if p == nil || !p.opMu.TryLock() {
		return status.Error(codes.Unavailable, "Go2 pairing service unavailable")
	}
	defer p.opMu.Unlock()
	if err := p.authorize(ctx); err != nil {
		return err
	}
	if !p.ownsPresence(c.Go2Binding) {
		return status.Error(codes.PermissionDenied, "Go2 campaign belongs to a different enrollment")
	}
	// The owner must still be able to stop or remove a plan after forgetting
	// the pairing. Starting it always requires the original pairing.
	if requirePairing {
		if _, ok := p.presenceLink(c.Go2Serial(), c.Go2Binding); !ok {
			return status.Error(codes.FailedPrecondition, "the Go2 pairing changed. Deploy the presence campaign again")
		}
	}
	return nil
}

// Callers hold opMu across the owner and session checks. The immutable
// pairing epoch survives reconnects and restarts, but not forget plus re-pair.
func (p *UnitreeService) ownsPresence(b *data.Go2Binding) bool {
	return b != nil && b.PairedAtUnixNanos > 0 && p.owner.Matches(unitree.PairingOwner{OrgID: b.OrgID, TenantUUID: b.TenantUUID, Local: b.Local})
}

func (p *UnitreeService) presenceLink(serial string, b *data.Go2Binding) (unitreeStreamLink, bool) {
	if serial == "" || !p.ownsPresence(b) {
		return nil, false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	session := p.sessions[serial]
	if session == nil || session.pairedAt.UnixNano() != b.PairedAtUnixNanos {
		return nil, false
	}
	link, _ := session.link.(unitreeStreamLink)
	return link, true
}

func (s *DataService) canReadGo2(ctx context.Context, frame *go2Frame) bool {
	p := s.go2.Load()
	if p == nil || !p.opMu.TryLock() {
		return false
	}
	defer p.opMu.Unlock()
	if p.authorize(ctx) != nil {
		return false
	}
	link, ok := p.presenceLink(frame.serial, frame.binding)
	return ok && link != nil && link.Connected() && link.Done() == frame.done
}

// Keep the second model out of memory while the robot is absent. Subscribing
// checks the binding again, as the pairing may change while the model loads.
func (s *DataService) go2Ready(c data.Campaign) bool {
	p := s.go2.Load()
	if p == nil {
		return false
	}
	if !p.opMu.TryLock() {
		// A simultaneous pairing-list request must not restart a running
		// detector. No new subscription or read can pass until the lock clears.
		return s.inference != nil && s.inference.inferenceActive(c.Name)
	}
	defer p.opMu.Unlock()
	link, ok := p.presenceLink(c.Go2Serial(), c.Go2Binding)
	return ok && link != nil && link.Connected()
}

type go2Subscription struct {
	link     unitreeStreamLink
	messages <-chan unitree.TopicMessage
	frames   <-chan unitree.VideoFrame
	close    func()
	posture  go2PostureWindow
	job      *campaignInferenceJob
}

func (j *campaignInferenceJob) subscribeGo2() (sensorSubscription, error) {
	p := j.owner.service.go2.Load()
	if p == nil || !p.opMu.TryLock() {
		return nil, errors.New("Go2 pairing service unavailable")
	}
	defer p.opMu.Unlock()
	link, ok := p.presenceLink(j.campaign.Go2Serial(), j.campaign.Go2Binding)
	if !ok {
		return nil, errors.New("the Go2 pairing changed. Deploy the presence campaign again")
	}
	if link == nil || !link.Connected() {
		return nil, errors.New("paired Go2 is disconnected")
	}
	messages, frames, closeSub, err := link.Subscribe([]string{go2PostureTopic}, true)
	if err != nil {
		return nil, errors.New("could not subscribe to the Go2 front camera")
	}
	return &go2Subscription{link: link, messages: messages, frames: frames, close: closeSub, job: j}, nil
}

func (s *go2Subscription) Close() { s.close() }

func (s *go2Subscription) Next(ctx context.Context) (SensorSample, error) {
	for {
		select {
		case <-ctx.Done():
			return SensorSample{}, ctx.Err()
		case <-s.link.Done():
			return SensorSample{}, errSensorProducerStopped
		case m, ok := <-s.messages:
			if !ok {
				return SensorSample{}, errSensorProducerStopped
			}
			s.posture.observe(m)
		case f, ok := <-s.frames:
			if !ok || !s.link.Connected() || len(f.AnnexB) == 0 {
				return SensorSample{}, errSensorProducerStopped
			}
			if age := time.Since(f.Received); age < 0 || age >= detectionRetention {
				return SensorSample{}, errors.New("invalid or stale Go2 camera frame")
			}
			j := s.job
			frame := &go2Frame{received: f.Received, posture: s.posture.at(f.Received), done: s.link.Done(),
				serial: j.campaign.Go2Serial(), binding: j.campaign.Go2Binding}
			j.mu.Lock()
			j.go2Frames.next++
			frame.id = j.go2Frames.next
			j.go2Frames.slots[frame.id%detectionCapacity] = frame
			j.mu.Unlock()
			return SensorSample{SampleID: frame.id, Encoding: "h264", Payload: f.AnnexB}, nil
		}
	}
}

// The decoder returns a packet handle, never a trusted timestamp or pose.
// The bounded table holds no images. Look up only the exact scored frame.
type go2Frame struct {
	id       uint64
	received time.Time
	posture  go2FramePosture
	serial   string
	binding  *data.Go2Binding
	done     <-chan struct{}
}

type go2FrameWindow struct {
	next, last uint64
	slots      [detectionCapacity]*go2Frame
}

// Called with the job lock held after checking the subscription generation.
func (j *campaignInferenceJob) publishGo2(result inference.Result, boxes []data.PictureDetection, now time.Time) {
	w := j.go2Frames
	frame := w.slots[result.FrameID%detectionCapacity]
	if frame == nil || frame.id != result.FrameID || frame.id <= w.last || now.Before(frame.received) || now.Sub(frame.received) >= detectionRetention {
		return
	}
	select {
	case <-frame.done:
		return
	default:
	}
	w.last = frame.id
	result.ReceivedAt = frame.received
	j.owner.service.detections.publishFrame(j.campaign, result, boxes, now, frame)
}
