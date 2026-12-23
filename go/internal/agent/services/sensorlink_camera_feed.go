package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/ipcam"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// A camera paired over SensorLink (mcusource) reaches the agent as whole
// frames, which are written into a v4l2loopback node in the MCU band so apps
// can open it like any camera. The hub must not read those frames back from
// that node: v4l2loopback serves one streaming reader at a time. MEASURED on
// v4l2loopback 0.15.4 (demo-iq9, 2026-10-19): while an app streamed from
// /dev/video96, a second opener got EBUSY from VIDIOC_S_FMT, VIDIOC_REQBUFS and
// read() alike, and only G_FMT succeeded. The module's max_openers counts
// opens, not readers. Reading the node made the hub and any app reading the
// camera directly mutually exclusive, so `wendy data` could not record a
// SensorLink camera while a viewer showed it.
//
// SensorFrameFeed hands the frames to the hub in-process instead: the writer
// that fills the node also offers each frame here, and the hub never opens the
// node.
type SensorFrameFeed struct {
	mu   sync.Mutex
	subs map[string]map[chan ros2camera.Frame]struct{}
	// sent is what the camera at each path sent last. A capture source says
	// what it hands on from it, since the node it would otherwise ask is a
	// loopback node that lists what the agent wrote into it.
	sent map[string]sensorCameraFrames
}

// sensorCameraFrames describes the frames a SensorLink camera sends.
type sensorCameraFrames struct {
	codec ros2camera.Codec
	// declared is the size its board declared at pairing. width and height
	// are the size of the picture itself for a JPEG frame that could be read,
	// and zero for one that could not.
	declared      [2]int
	width, height uint32
	framerate     uint32
	arrivals      sensorFrameArrivals
}

// The feed sees the camera even before a viewer joins. Measure delivery here,
// independently of the board's clock and the rate it declared at pairing.
type sensorFrameArrivals struct {
	last time.Time
	gaps [3]time.Duration
}

func (a *sensorFrameArrivals) observe(now time.Time) {
	gap := now.Sub(a.last)
	if a.last.IsZero() || gap <= 0 || gap >= sensorFrameStall {
		a.gaps = [3]time.Duration{}
	} else {
		a.gaps = [3]time.Duration{gap, a.gaps[0], a.gaps[1]}
	}
	a.last = now
}

// One late frame should not shorten a fast camera's GOP. Use the median
// of the last three gaps. With two gaps the zero slot makes us take the
// shorter one, and with fewer the rate is still unknown.
func (a sensorFrameArrivals) frameRate() uint32 {
	slices.Sort(a.gaps[:])
	period := a.gaps[1]
	if period == 0 {
		return 0
	}
	return uint32(max(1, (time.Second+period/2)/period))
}

// Wake the sampler after the hub offers a picture to the encoder. A separate
// subscription could miss a picture already on its way through capture.
type sensorEncoderSample struct {
	queue   <-chan *videoFrame
	offered chan struct{}
}

func (s sensorEncoderSample) notify() {
	if len(s.queue) == 0 {
		return
	}
	select {
	case s.offered <- struct{}{}:
	default:
	}
}

// Sample up to two intervals so one delayed picture doesn't turn a fast
// stream into all keyframes. The child starts reading the queue only after
// this returns. A wake left over from an earlier launch is harmless.
func (f *SensorFrameFeed) encoderRate(ctx context.Context, path string, sample sensorEncoderSample) uint32 {
	var pendingSince time.Time
	for {
		sent, known := f.framesAt(path)
		a := sent.arrivals
		if fps := a.frameRate(); fps > 0 || !known {
			return fps
		}

		// Capture owns the stall deadline between writers. Measure only
		// the current writer, but never extend the wait for a picture
		// already received during this launch, even if its writer closed.
		if pendingSince.IsZero() && len(sample.queue) > 0 {
			pendingSince = time.Now()
		}
		first := a.last.Add(-a.gaps[0])
		if !pendingSince.IsZero() && (first.IsZero() || pendingSince.Before(first)) {
			first = pendingSince
		}
		var timeout <-chan time.Time
		if !first.IsZero() {
			if remaining := time.Until(first.Add(time.Second / 2)); remaining > 0 {
				timeout = time.After(remaining)
			} else if gap := a.gaps[0]; gap > 0 {
				return uint32(max(1, (time.Second+gap/2)/gap))
			} else {
				return 1
			}
		}
		select {
		case <-ctx.Done():
			return 0
		case <-sample.offered:
		case <-timeout:
		}
	}
}

func describeSensorFrame(frame ros2camera.Frame) sensorCameraFrames {
	sent := sensorCameraFrames{codec: frame.Codec, declared: [2]int{frame.Width, frame.Height}, framerate: frame.FrameRate}
	if frame.Codec != ros2camera.CodecMJPEG {
		sent.width, sent.height = uint32(max(frame.Width, 0)), uint32(max(frame.Height, 0))
	} else if cfg, err := jpeg.DecodeConfig(bytes.NewReader(frame.Data)); err == nil {
		sent.width, sent.height = uint32(cfg.Width), uint32(cfg.Height)
	}
	return sent
}

// note records what a capture read off a frame of the camera at path.
func (f *SensorFrameFeed) note(path string, sent sensorCameraFrames) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sent == nil {
		f.sent = make(map[string]sensorCameraFrames)
	}
	sent.arrivals = f.sent[path].arrivals
	f.sent[path] = sent
}

// framesAt is what the camera at path sent last, since the agent started.
func (f *SensorFrameFeed) framesAt(path string) (sent sensorCameraFrames, known bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sent, known = f.sent[path]
	return sent, known
}

// sensorFrameBuffer is how many frames a subscriber may fall behind before the
// oldest is dropped. A slow encoder must never stall the SensorLink reader,
// which also feeds the node apps read.
const sensorFrameBuffer = 4

// sensorFrameStall bounds the wait for a SensorLink camera's next frame,
// including its first. The feed outlives the node writer, so a board that
// drops off Wi-Fi and reconnects resumes the same stream; only a camera that
// stays silent ends it. A var so tests can shorten it.
var sensorFrameStall = 30 * time.Second

// NewSensorFrameFeed returns an empty feed. Wire it into both sides at
// startup: VideoService.SetSensorFrameFeed, and WrapWriters around the frame
// writer factory mcusource is given.
func NewSensorFrameFeed() *SensorFrameFeed {
	return &SensorFrameFeed{subs: make(map[string]map[chan ros2camera.Frame]struct{}), sent: make(map[string]sensorCameraFrames)}
}

// WrapWriters returns a writer factory that offers every frame written to a
// node to the feed's subscribers for that node's path, before writing it to the
// node with newWriter's writer.
func (f *SensorFrameFeed) WrapWriters(newWriter func(path string) ros2camera.CameraWriter) func(path string) ros2camera.CameraWriter {
	return func(path string) ros2camera.CameraWriter {
		return &sensorFeedWriter{feed: f, path: path, next: newWriter(path)}
	}
}

type sensorFeedWriter struct {
	feed *SensorFrameFeed
	path string
	next ros2camera.CameraWriter
}

// WriteFrame publishes first, so the hub keeps its frames even when the node
// cannot be written (for example a kernel without v4l2loopback).
func (w *sensorFeedWriter) WriteFrame(frame ros2camera.Frame) error {
	w.feed.publish(w.path, frame)
	return w.next.WriteFrame(frame)
}

// Keep subscribers and the last format across reconnects. A new writer may
// represent a different camera on this node, so it must measure its own rate.
func (w *sensorFeedWriter) Close() error {
	w.feed.mu.Lock()
	if sent, ok := w.feed.sent[w.path]; ok {
		sent.arrivals = sensorFrameArrivals{}
		w.feed.sent[w.path] = sent
	}
	w.feed.mu.Unlock()
	return w.next.Close()
}

func (f *SensorFrameFeed) subscribe(path string) (<-chan ros2camera.Frame, func()) {
	ch := make(chan ros2camera.Frame, sensorFrameBuffer)
	f.mu.Lock()
	if f.subs[path] == nil {
		f.subs[path] = make(map[chan ros2camera.Frame]struct{})
	}
	f.subs[path][ch] = struct{}{}
	f.mu.Unlock()
	return ch, func() {
		f.mu.Lock()
		delete(f.subs[path], ch)
		if len(f.subs[path]) == 0 {
			delete(f.subs, path)
		}
		f.mu.Unlock()
	}
}

func (f *SensorFrameFeed) publish(path string, frame ros2camera.Frame) {
	f.publishAt(path, frame, time.Now())
}

func (f *SensorFrameFeed) publishAt(path string, frame ros2camera.Frame, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// A picture's header is read again only when what the board declares
	// changes: it is not read for every frame of a camera nobody captures.
	last, known := f.sent[path]
	if !known || last.codec != frame.Codec || last.declared != [2]int{frame.Width, frame.Height} ||
		last.framerate != frame.FrameRate || last.width == 0 {
		if f.sent == nil {
			f.sent = make(map[string]sensorCameraFrames)
		}
		last = describeSensorFrame(frame)
	}
	last.arrivals.observe(now)
	f.sent[path] = last
	subs := f.subs[path]
	if len(subs) == 0 {
		return
	}
	// Subscribers hold a frame while the link reads the next one, so they get
	// their own copy rather than the transport's buffer.
	frame.Data = bytes.Clone(frame.Data)
	for ch := range subs {
		select {
		case ch <- frame:
			continue
		default:
		}
		// Full: drop the oldest, so a subscriber that catches up encodes what
		// the camera sees now rather than what it saw a moment ago.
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

// SetSensorFrameFeed makes the hub capture SensorLink cameras from feed rather
// than from their nodes. Call once at startup, before serving.
func (s *VideoService) SetSensorFrameFeed(feed *SensorFrameFeed) { s.sensorFrames = feed }

// SetSensorCameraIdentities is wired before serving. The callback returns a
// fresh snapshot, so a stale camera number never becomes a persisted identity.
func (s *VideoService) SetSensorCameraIdentities(read func() map[uint32]string) {
	s.sensorCameraIdentities = read
}

// isSensorLinkCameraPath reports whether path is a node in the MCU band, where
// mcusource mounts SensorLink cameras.
func isSensorLinkCameraPath(path string) bool {
	num, ok := strings.CutPrefix(path, "/dev/video")
	if !ok {
		return false
	}
	id, err := strconv.ParseUint(num, 10, 32)
	return err == nil && id >= ipcam.MCUBandStart && id <= ipcam.MCUBandEnd
}

// errSensorFeedNotJPEG hands a SensorLink camera that streams H.264 on to the
// sources that read its node: pictures and H.264 are derived here from JPEG
// frames only, and no board sends H.264 yet to verify a pass-through against.
var errSensorFeedNotJPEG = errors.New("SensorLink camera does not send JPEG")

const (
	sensorLinkRawWhy = "SensorLink camera sends JPEG; raw frames are not offered"
	// sensorLinkArrivalClock is the clock domain of a frame its board did not
	// stamp, or that nothing placed: its time is when it arrived at the agent.
	sensorLinkArrivalClock = "SENSORLINK_CAMERA/AGENT_RECEIPT"
)

// nativeSensorLinkSource hands on the whole JPEG frames of a camera paired
// over SensorLink as that camera's own, from the feed and never from its node.
var nativeSensorLinkSource = nativeCaptureSource{
	format: "SensorLink JPEG",
	applies: func(s *VideoService, path string) bool {
		return s.sensorFrames != nil && isSensorLinkCameraPath(path)
	},
	frames: (*VideoService).sensorLinkFrames,
	accept: func(s *VideoService, cam localCamera) (func(context.Context) error, string) {
		if cam.hub == nil {
			return nil, "the capture does not feed a camera hub"
		}
		return func(ctx context.Context) error { return s.captureSensorLinkCamera(ctx, cam) }, ""
	},
	gaveWay: func(_ *VideoService, _ localCamera, err error) (string, bool) {
		return errSensorFeedNotJPEG.Error(), errors.Is(err, errSensorFeedNotJPEG)
	},
}

// sensorLinkFrames goes by what the camera sent last: its board sends one
// size at the rate it declared, and a capture can ask it for no other.
func (s *VideoService) sensorLinkFrames(path string, req *agentpb.StreamVideoRequest) (frames ownFrames, declined string, passes bool) {
	sent, known := s.sensorFrames.framesAt(path)
	switch {
	case !known:
		return ownFrames{}, "the camera has sent no frame since the agent started, so what it sends is known only once it does", false
	case sent.codec != ros2camera.CodecMJPEG:
		return ownFrames{}, errSensorFeedNotJPEG.Error(), true
	case sent.width == 0 || sent.height == 0:
		return ownFrames{}, "the last frame the camera sent is not a JPEG picture that can be read", false
	}
	if why := sensorLinkRequestNotServed(req, sent.width, sent.height); why != nil {
		return ownFrames{}, status.Convert(why).Message(), false
	}
	if _, err := s.derivedLayerFor(nil, videoCodecMJPEG, path, sent.width, sent.height, 0); err != nil {
		return ownFrames{}, fmt.Sprintf("pictures and H.264 cannot be derived from its frames on this device: %v", err), false
	}
	return ownFrames{codec: videoCodecMJPEG, width: sent.width, height: sent.height, framerate: sent.framerate}, "", false
}

// sensorLinkRequestNotServed is why a camera that sends width x height JPEG
// frames is not captured as req asks, or nil.
func sensorLinkRequestNotServed(req *agentpb.StreamVideoRequest, width, height uint32) error {
	switch {
	case req.GetCodec() == agentpb.VideoCodec_VIDEO_CODEC_RAW:
		return errRawUnavailable(sensorLinkRawWhy)
	case req.GetFramerate() != 0:
		return status.Error(codes.InvalidArgument, "SensorLink camera capture uses the source's frame timing; omit the requested frame rate")
	case (req.GetWidth() != 0 || req.GetHeight() != 0) && (req.GetWidth() != width || req.GetHeight() != height):
		return status.Errorf(codes.InvalidArgument, "SensorLink camera sends %dx%d and no other size; omit the requested size", width, height)
	}
	return nil
}

// captureSensorLinkCamera hands a SensorLink camera's JPEG frames from the
// feed to its hub, each with the time and the number it arrived with, until
// ctx ends, the camera goes silent for sensorFrameStall, or its format
// changes: the derived layer's caps are fixed for the life of a stream, so
// another format needs another producer.
func (s *VideoService) captureSensorLinkCamera(ctx context.Context, cam localCamera) error {
	path := cam.path
	frames, unsubscribe := s.sensorFrames.subscribe(path)
	defer unsubscribe()
	first, err := nextSensorFrame(ctx, frames)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return status.Errorf(codes.Unavailable, "SensorLink camera %s is not streaming: %v", path, err)
	}
	if first.Codec != ros2camera.CodecMJPEG {
		return errSensorFeedNotJPEG
	}
	// The frame's own header is authoritative for the layer's caps; the size
	// the board declared at pairing is only what it promised.
	sent := describeSensorFrame(first)
	if sent.width == 0 || sent.height == 0 {
		if cam.req.GetCodec() == agentpb.VideoCodec_VIDEO_CODEC_RAW {
			return errRawUnavailable(sensorLinkRawWhy)
		}
		return status.Errorf(codes.DataLoss, "SensorLink camera %s sent an unreadable JPEG", path)
	}
	s.sensorFrames.note(path, sent)
	if err := sensorLinkRequestNotServed(cam.req, sent.width, sent.height); err != nil {
		return err
	}
	layer, err := s.derivedLayerFor(cam.hub, videoCodecMJPEG, path, sent.width, sent.height, sent.framerate)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "pictures and H.264 cannot be derived from the frames of SensorLink camera %s on this device: %v", path, err)
	}
	var sample sensorEncoderSample
	if keyframeIntervalFrames(layer.framerate) > 1 && keyframeArg(layer.encoder.element, 1) != "" {
		sample = sensorEncoderSample{queue: layer.feed, offered: make(chan struct{}, 1)}
		layer.observedFrameRate = func(ctx context.Context) uint32 {
			return s.sensorFrames.encoderRate(ctx, path, sample)
		}
	}
	clock := readProducedClock()
	send := cam.sendDeciding(func() { layer.offerTo(cam.sink) })
	return s.captureDeriving(ctx, cam.hub, layer, func(ctx context.Context) error {
		for frame := first; ; {
			if !send(frame.Data, sensorFrameStamp(frame, clock, time.Now()), videoCodecMJPEG) {
				return nil
			}
			sample.notify()
			next, err := nextSensorFrame(ctx, frames)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return status.Errorf(codes.Unavailable, "SensorLink camera %s stopped: %v", path, err)
			}
			if next.Codec != first.Codec || next.Width != first.Width || next.Height != first.Height {
				return fmt.Errorf("SensorLink camera %s changed from %dx%d to %dx%d", path, first.Width, first.Height, next.Width, next.Height)
			}
			frame = next
		}
	})
}

// sensorFrameStamp is the capture time and the source's own number of a frame
// from the feed. A frame placed by its board's clock carries that time on
// CLOCK_MONOTONIC too, as a produced frame does, so a recording times it by
// when it was taken; one that was not is timed by its arrival, which is now
// for a frame that arrived with no time at all.
func sensorFrameStamp(frame ros2camera.Frame, clock producedClock, now time.Time) frameTimestamp {
	taken := frame.Captured
	if taken.IsZero() {
		taken = now
	}
	stamp := frameTimestamp{wallNs: uint64(taken.UnixNano()), nativeNs: taken.UnixNano(), nativeClock: sensorLinkArrivalClock,
		sequence: frame.Sequence, sequenceValid: frame.Sequenced, auAligned: true, native: true}
	if frame.SourceTimed && clock.monotonicNs != 0 {
		stamp.nativeNs, stamp.nativeClock = clock.monotonic(taken), producedFrameClock
		stamp.placedWithinNanos, stamp.placedOneWay = frame.CaptureUncertainty.Nanoseconds(), !frame.EchoPlaced
	}
	return stamp
}

func nextSensorFrame(ctx context.Context, frames <-chan ros2camera.Frame) (ros2camera.Frame, error) {
	timer := time.NewTimer(sensorFrameStall)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ros2camera.Frame{}, ctx.Err()
	case frame := <-frames:
		return frame, nil
	case <-timer.C:
		return ros2camera.Frame{}, fmt.Errorf("no frame for %s", sensorFrameStall)
	}
}
