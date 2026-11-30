package services

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A produced source is a capture source whose frames are made inside the
// agent: there is no device node to open and no stream to read. Its maker
// publishes whole JPEG pictures, each with the time and the number its maker
// gives it, and the hub takes them as it takes a webcam's own JPEG frames
// (nativeJPEGSource): they are the source's own frames, and pictures and
// H.264 are derived from them on demand by the same layer, so every derived
// frame keeps the number and the time of the picture it was made from.
//
// A produced source exists from addProducedSource until its remove function
// is called. It is never listed as a camera and has no device number; only
// what holds its key can join its hub.

// producedHubKeyPrefix marks a hub key as naming a produced source. Hub keys
// are opaque strings, so every kind of source shares one map.
const producedHubKeyPrefix = "produced:"

// producedFrameClock is the clock domain of a produced frame's own time: the
// time its maker placed it at, carried on CLOCK_MONOTONIC as a camera frame's
// kernel capture time is, so that a recording times both by one rule.
const producedFrameClock = "CLOCK_MONOTONIC_SAMPLE_PLACED"

// capturedOnMonotonicClock reports whether a frame's own time says when it
// was taken, on CLOCK_MONOTONIC: the kernel's stamp on a camera buffer, or
// the time a produced frame's maker placed it at.
func capturedOnMonotonicClock(clock string) bool {
	return clock == v4l2MonotonicClock || clock == producedFrameClock
}

// producedClock moves a maker's time onto CLOCK_MONOTONIC. It is read once
// for a capture, so two frames are exactly as far apart on that clock as
// their maker placed them, whatever each waited before it was handed on.
type producedClock struct {
	at          time.Time
	monotonicNs int64
}

func readProducedClock() producedClock {
	return producedClock{at: time.Now(), monotonicNs: monotonicNs()}
}

func (c producedClock) monotonic(taken time.Time) int64 {
	return c.monotonicNs + taken.Sub(c.at).Nanoseconds()
}

// producedFrameBuffer is how many pictures a hub may fall behind before the
// oldest is dropped. The maker is never stalled.
const producedFrameBuffer = 4

// producedFrame is one whole picture made inside the agent.
type producedFrame struct {
	jpeg          []byte
	width, height int
	// taken is the time the picture is of, and number counts what it was made
	// from, so a gap in the numbers is something no picture was made of.
	taken  time.Time
	number uint32
}

type producedSource struct {
	mu   sync.Mutex
	subs map[chan producedFrame]struct{}
	// gone is closed when the source is removed.
	gone chan struct{}
}

// wanted reports whether anything would take a picture published now, so a
// maker need not draw one nobody reads.
func (p *producedSource) wanted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.subs) > 0
}

func (p *producedSource) subscribe() (<-chan producedFrame, func()) {
	ch := make(chan producedFrame, producedFrameBuffer)
	p.mu.Lock()
	p.subs[ch] = struct{}{}
	p.mu.Unlock()
	return ch, func() {
		p.mu.Lock()
		delete(p.subs, ch)
		p.mu.Unlock()
	}
}

// publish hands frame to the hub that captures this source, if one does. The
// frame's bytes are the subscribers' from here on.
func (p *producedSource) publish(frame producedFrame) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for ch := range p.subs {
		select {
		case ch <- frame:
			continue
		default:
		}
		// Full: drop the oldest, as the SensorLink camera feed does.
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- frame:
		default:
		}
	}
}

// addProducedSource makes a produced source named name and returns the hub
// key that captures it. remove ends it: a hub capturing it stops, and the key
// names nothing again.
func (s *VideoService) addProducedSource(name string) (key string, source *producedSource, remove func(), err error) {
	key = producedHubKeyPrefix + name
	source = &producedSource{subs: make(map[chan producedFrame]struct{}), gone: make(chan struct{})}
	s.producedMu.Lock()
	defer s.producedMu.Unlock()
	if s.produced[key] != nil {
		return "", nil, nil, fmt.Errorf("%s is already a source", key)
	}
	if s.produced == nil {
		s.produced = make(map[string]*producedSource)
	}
	s.produced[key] = source
	var once sync.Once
	return key, source, func() {
		once.Do(func() {
			s.producedMu.Lock()
			delete(s.produced, key)
			s.producedMu.Unlock()
			close(source.gone)
		})
	}, nil
}

func (s *VideoService) producedSourceAt(key string) *producedSource {
	s.producedMu.Lock()
	defer s.producedMu.Unlock()
	return s.produced[key]
}

// captureProducedSource hands a produced source's pictures to its hub until
// ctx ends, the source is removed, it stays silent for sensorFrameStall, or
// its pictures change size: the derived layer's caps are fixed for the life
// of a stream, so another size needs another producer.
func (s *VideoService) captureProducedSource(ctx context.Context, h *deviceHub, key string) error {
	source := s.producedSourceAt(key)
	if source == nil {
		return status.Errorf(codes.NotFound, "%s is not a source: nothing produces it now", strings.TrimPrefix(key, producedHubKeyPrefix))
	}
	frames, unsubscribe := source.subscribe()
	defer unsubscribe()
	next := func(ctx context.Context) (producedFrame, error) {
		stall := time.NewTimer(sensorFrameStall)
		defer stall.Stop()
		select {
		case <-ctx.Done():
			return producedFrame{}, ctx.Err()
		case <-source.gone:
			return producedFrame{}, context.Canceled
		case frame := <-frames:
			return frame, nil
		case <-stall.C:
			return producedFrame{}, status.Errorf(codes.Unavailable, "%s produced no picture for %s", key, sensorFrameStall)
		}
	}
	first, err := next(ctx)
	if err != nil {
		return err
	}
	clock := readProducedClock()
	if clock.monotonicNs == 0 {
		return status.Errorf(codes.Internal, "the monotonic clock cannot be read, so %s has no capture times", key)
	}
	// The rate is whatever the maker's readings arrive at, which nothing
	// states ahead of them, so the layer is left its own default.
	layer, err := s.derivedLayerFor(h, videoCodecMJPEG, key, uint32(first.width), uint32(first.height), 0)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "video cannot be made of %s on this device: %v", key, err)
	}
	return s.captureDeriving(ctx, h, layer, func(ctx context.Context) error {
		offered := false
		for frame := first; ; {
			stamp := frameTimestamp{wallNs: uint64(frame.taken.UnixNano()), nativeNs: clock.monotonic(frame.taken), nativeClock: producedFrameClock, sequence: frame.number, sequenceValid: true, auAligned: true, native: true}
			if !h.produceCaptured(frame.jpeg, stamp, videoCodecMJPEG) {
				return nil
			}
			if !offered {
				// The first frame handed on is the proof this is the path
				// in use, as for a native capture (captureLocalCamera).
				offered = true
				layer.offerTo(h)
				h.nativeOffered()
			}
			if frame, err = next(ctx); err != nil {
				return err
			}
			if frame.width != first.width || frame.height != first.height {
				return fmt.Errorf("%s changed from %dx%d to %dx%d", key, first.width, first.height, frame.width, frame.height)
			}
		}
	})
}
