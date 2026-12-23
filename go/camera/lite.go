package camera

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"github.com/wendylabsinc/wendy/go/sensorlink"
)

type LiteClient interface {
	GetSensorManifest(time.Duration) (*sensorlinkpb.SensorManifest, error)
	SensorLinkSubscribe([]uint32, time.Duration) error
	SensorLinkUnsubscribe([]uint32, time.Duration) error
	AddSensorDataListener(func(*sensorlinkpb.SensorData)) func()
	// Done returns a stable, non-nil channel unique to this connection.
	Done() <-chan struct{}
	Close() error
}

// WendyCom unsubscribes by channel ID. Reserve the channel until the
// unsubscribe finishes, including cleanup after a failed subscription.
type liteChannel struct {
	done    <-chan struct{}
	channel uint32
}

var activeLiteChannels sync.Map // liteChannel -> struct{}

type LiteStream struct {
	liteChannel
	ctx    context.Context
	client LiteClient
	h264   bool
	frames chan *sensorlink.SensorFrame
	stop   chan struct{}
	remove func()
	once   sync.Once
	mu     sync.Mutex
	closed bool
	asm    sensorlink.Assembler
	// H.264 frames after a gap depend on missing data. Resume at a keyframe.
	waitKeyframe bool
	haveSeq      bool
	seq          uint32
}

// OpenLite starts a bounded subscription on an existing WendyCom connection.
// Only one stream may use a given channel on a connection at a time.
// Close the stream when done. Caller owns the underlying client.
func OpenLite(ctx context.Context, client LiteClient, ch *sensorlinkpb.SensorDescriptor) (*LiteStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch ch.GetVideo().GetCodec() {
	case sensorlinkpb.VideoFormat_H264, sensorlinkpb.VideoFormat_MJPEG:
	default:
		return nil, fmt.Errorf("this SensorLink camera uses an unsupported video codec")
	}
	queueSize := 8
	if ch.GetVideo().GetCodec() == sensorlinkpb.VideoFormat_MJPEG {
		queueSize = 1
	}
	key := liteChannel{done: client.Done(), channel: ch.GetChannelId()}
	if key.done == nil {
		return nil, fmt.Errorf("SensorLink client requires a connection lifetime channel")
	}
	if _, loaded := activeLiteChannels.LoadOrStore(key, struct{}{}); loaded {
		return nil, fmt.Errorf("SensorLink camera channel %d is already open", key.channel)
	}
	s := &LiteStream{
		ctx: ctx, client: client, liteChannel: key,
		h264:   ch.GetVideo().GetCodec() == sensorlinkpb.VideoFormat_H264,
		frames: make(chan *sensorlink.SensorFrame, queueSize), stop: make(chan struct{}),
	}
	s.waitKeyframe = s.h264
	// The board may send data before acknowledging the subscription.
	s.remove = client.AddSensorDataListener(s.deliver)
	if err := client.SensorLinkSubscribe([]uint32{s.channel}, 3*time.Second); err != nil {
		s.Close()
		return nil, fmt.Errorf("subscribing to SensorLink camera: %w", err)
	}
	return s, nil
}

func (s *LiteStream) deliver(d *sensorlinkpb.SensorData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || d == nil || d.GetChannelId() != s.channel {
		return
	}
	if len(d.GetPayload()) > sensorlink.MaxFrameBytes {
		s.asm = sensorlink.Assembler{}
		s.waitKeyframe = s.h264
		return
	}
	f := s.asm.Add(d)
	if f == nil {
		return
	}
	if s.h264 && s.haveSeq && f.Seq != s.seq+1 {
		s.waitKeyframe = true
	}
	s.haveSeq, s.seq = true, f.Seq
	if s.waitKeyframe && f.Flags&sensorlink.FlagKeyframe == 0 {
		return
	}
	// JPEG frames decode independently. Replace the waiting frame so a slow
	// viewer resumes at the latest image instead of draining stale images.
	if !s.h264 {
		select {
		case <-s.frames:
		default:
		}
	}
	select {
	case s.frames <- f:
		s.waitKeyframe = false
	default:
		// Never block WendyCom's read loop, which also receives command
		// replies. Only complete frames enter this bounded queue.
		s.waitKeyframe = s.h264
	}
}

func (s *LiteStream) Recv() (*sensorlink.SensorFrame, error) {
	select {
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case <-s.stop:
		return nil, io.EOF
	case <-s.done:
		return nil, fmt.Errorf("SensorLink camera disconnected: %w", io.ErrUnexpectedEOF)
	case f := <-s.frames:
		return f, nil
	}
}

func (s *LiteStream) Close() {
	s.once.Do(func() {
		defer activeLiteChannels.Delete(s.liteChannel)
		s.remove()
		s.mu.Lock()
		s.closed = true
		s.asm = sensorlink.Assembler{}
		close(s.stop)
		s.mu.Unlock()
		select {
		case <-s.done:
		default:
			// Disconnecting also releases the subscription if this request fails.
			s.client.SensorLinkUnsubscribe([]uint32{s.channel}, time.Second)
		}
	})
}

// Buffered reports the number of complete frames waiting for a reader.
func (s *LiteStream) Buffered() int { return len(s.frames) }
