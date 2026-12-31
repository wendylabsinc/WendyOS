package mcusource

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
)

const sensorFIFOFrames = 8

// genericFIFOFrames bounds generic samples independently of media.
const genericFIFOFrames = 8

// cameraRunFrames bounds the frames one camera may have pending at once.
const cameraRunFrames = 8

// cameraMaxWait is how long a pending camera frame may wait for the consumer
// before a newer frame of that camera replaces it. It is shorter than a frame
// interval at 30 fps, so a consumer that falls a frame behind resumes at the
// newest frame, while frames that only arrive together are all delivered.
const cameraMaxWait = 25 * time.Millisecond

// frameSink accepts complete frames without blocking the transport reader.
// offer reports backpressure drops, including superseded camera frames.
// The transport serializes offer with finish.
type frameSink interface {
	offer(*sensorlink.SensorFrame) int
	finish()
}

type channelFrameSink chan *sensorlink.SensorFrame

func (s channelFrameSink) offer(frame *sensorlink.SensorFrame) int {
	select {
	case s <- frame:
		return 0
	default:
		return 1
	}
}
func (s channelFrameSink) finish() { close(s) }

// liveFrameTransport lets the pairing supervisor choose a queue after it has
// validated the manifest and mounted its live sensors. Ordinary Stream callers
// retain their existing FIFO policy.
type liveFrameTransport interface {
	streamFrames(context.Context, []uint32, frameSink) (func() error, error)
}

// liveFrameQueue gives each MJPEG camera one turn in the media queue, alongside
// the existing eight-frame FIFO for audio and dependent video codecs. A turn
// holds a short run of frames, so frames that arrive together, as after a
// network stall, are all delivered. A frame that has waited longer than
// cameraMaxWait means the consumer is behind, and the camera's next frame
// replaces it. Replacing within the turn preserves fairness between cameras.
// Receiving under the same lock avoids holding a stale frame in a blocked
// channel send.
//
// Generic frames have their own drop-newest FIFO. The consumer alternates
// between media and generic frames when both have work.
type liveFrameQueue struct {
	mu             sync.Mutex
	latest         map[uint32]bool
	mediaPending   []*frameRun
	mediaFIFO      int
	genericSamples map[uint32]uint32
	genericPending []*sensorlink.SensorFrame
	genericNext    bool
	closed         bool
	stopWaiting    context.CancelFunc
	wake           chan struct{}

	// Only the consumer changes busy. A worker returns exactly one result
	// per busy camera, including on cancellation.
	busy    map[uint32]bool
	checked chan liveFrame
}

type liveFrame struct {
	*sensorlink.SensorFrame
	checkStarted       time.Time
	usable, unverified bool
}

// EOF stops waiting for a decode buffer. Already acquired checks and
// queued frames that can be handled immediately still drain normally.
func (q *liveFrameQueue) untilClosed(ctx context.Context) context.Context {
	q.mu.Lock()
	defer q.mu.Unlock()
	wait, cancel := context.WithCancel(ctx)
	if q.closed {
		cancel()
	} else {
		q.stopWaiting = cancel
	}
	return wait
}

// A large JPEG can wait for decode capacity. Leave later pictures from
// just this camera in their usual bounded run, so other inputs keep moving.
func (q *liveFrameQueue) checkJPEG(ctx, wait context.Context, frame liveFrame, late bool) {
	if q.busy == nil {
		q.busy = make(map[uint32]bool)
		q.checked = make(chan liveFrame, len(q.latest))
	}
	q.busy[frame.ChannelID] = true
	frame.checkStarted = time.Now()
	go func() {
		frame.usable, frame.unverified = verifyFirstJPEG(ctx, wait, frame.Payload, late)
		q.checked <- frame
	}()
}

func (q *liveFrameQueue) finishChecks() {
	for len(q.busy) > 0 {
		delete(q.busy, (<-q.checked).ChannelID)
	}
}

// frameRun is one channel's turn in the queue: a single FIFO frame, or the
// frames a camera has waiting, oldest first.
type frameRun struct {
	channel uint32
	frames  []pendingFrame
}

type pendingFrame struct {
	frame   *sensorlink.SensorFrame
	arrived time.Time
}

// makeRoom discards the frames that a frame arriving now supersedes: those
// that have waited too long, or the oldest one when the run is full.
func (r *frameRun) makeRoom(now time.Time) int {
	discarded := 0
	for discarded < len(r.frames) && now.Sub(r.frames[discarded].arrived) > cameraMaxWait {
		discarded++
	}
	if discarded == 0 && len(r.frames) == cameraRunFrames {
		discarded = 1
	}
	r.frames = slices.Delete(r.frames, 0, discarded)
	return discarded
}

func newLiveFrameQueue(latest []uint32, genericSamples map[uint32]uint32) *liveFrameQueue {
	q := &liveFrameQueue{
		latest:         make(map[uint32]bool, len(latest)),
		genericSamples: genericSamples,
		wake:           make(chan struct{}, 1),
	}
	for _, id := range latest {
		q.latest[id] = true
	}
	return q
}

func (q *liveFrameQueue) notify() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *liveFrameQueue) offer(frame *sensorlink.SensorFrame) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return 0
	}
	if sampleBytes, generic := q.genericSamples[frame.ChannelID]; generic {
		// Invalid frames do not use queue capacity or count as backpressure.
		if !ValidGenericPayloadSize(len(frame.Payload), sampleBytes) {
			return 0
		}
		if len(q.genericPending) == genericFIFOFrames {
			return 1
		}
		q.genericPending = append(q.genericPending, frame)
		q.notify()
		return 0
	}
	arrival := pendingFrame{frame: frame, arrived: time.Now()}
	if q.latest[frame.ChannelID] {
		for _, run := range q.mediaPending {
			if run.channel == frame.ChannelID {
				discarded := run.makeRoom(arrival.arrived)
				run.frames = append(run.frames, arrival)
				return discarded
			}
		}
	} else {
		if q.mediaFIFO == sensorFIFOFrames {
			return 1
		}
		q.mediaFIFO++
	}
	q.mediaPending = append(q.mediaPending, &frameRun{channel: frame.ChannelID, frames: []pendingFrame{arrival}})
	q.notify()
	return 0
}

func (q *liveFrameQueue) next(ctx context.Context) (liveFrame, bool) {
	for {
		if ctx.Err() != nil {
			return liveFrame{}, false
		}
		select {
		case f := <-q.checked:
			delete(q.busy, f.ChannelID)
			return f, true
		default:
		}
		q.mu.Lock()
		i := 0
		for i < len(q.mediaPending) && q.busy[q.mediaPending[i].channel] {
			i++
		}
		if len(q.genericPending) > 0 && (q.genericNext || i == len(q.mediaPending)) {
			frame := q.genericPending[0]
			q.genericPending = slices.Delete(q.genericPending, 0, 1)
			q.genericNext = false
			q.mu.Unlock()
			return liveFrame{SensorFrame: frame}, true
		}
		if i < len(q.mediaPending) {
			run := q.mediaPending[i]
			frame := run.frames[0].frame
			run.frames = slices.Delete(run.frames, 0, 1)
			q.mediaPending = slices.Delete(q.mediaPending, i, i+1)
			if !q.latest[run.channel] {
				q.mediaFIFO--
			} else if len(run.frames) > 0 {
				// The rest of the run waits its turn behind the other channels.
				q.mediaPending = append(q.mediaPending, run)
			}
			q.genericNext = true
			q.mu.Unlock()
			return liveFrame{SensorFrame: frame}, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed && len(q.busy) == 0 {
			return liveFrame{}, false
		}
		select {
		case f := <-q.checked:
			delete(q.busy, f.ChannelID)
			return f, true
		case <-q.wake:
		case <-ctx.Done():
			return liveFrame{}, false
		}
	}
}

func (q *liveFrameQueue) finish() {
	q.mu.Lock()
	q.closed = true
	if q.stopWaiting != nil {
		q.stopWaiting()
	}
	q.mu.Unlock()
	q.notify()
}

// streamLiveFrames uses the pairing queue for MJPEG freshness or generic
// sensor isolation. Ordinary Stream callers keep their original FIFO.
func streamLiveFrames(ctx context.Context, tr SensorTransport, channels, latest []uint32, genericSamples map[uint32]uint32) (func() (liveFrame, bool), *liveFrameQueue, func() error, error) {
	if live, ok := tr.(liveFrameTransport); ok && (len(latest) > 0 || len(genericSamples) > 0) {
		queue := newLiveFrameQueue(latest, genericSamples)
		closeStream, err := live.streamFrames(ctx, channels, queue)
		return func() (liveFrame, bool) { return queue.next(ctx) }, queue, closeStream, err
	}
	frames, closeStream, err := tr.Stream(ctx, channels)
	return func() (liveFrame, bool) {
		frame, ok := <-frames
		return liveFrame{SensorFrame: frame}, ok
	}, nil, closeStream, err
}
