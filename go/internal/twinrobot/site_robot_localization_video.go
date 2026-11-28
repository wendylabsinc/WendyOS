package twinrobot

import (
	"sync/atomic"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// The existing video subscriber owns the bytes. Keep one immutable access unit
// independently of the preview queue, and do no pixel decoding while matching LiDAR.
type localizationVideoBuffer struct {
	latest atomic.Pointer[pb.UnitreeVideoFrame]
}

func (b *localizationVideoBuffer) capture(frame *pb.UnitreeVideoFrame) {
	if frame.GetReceivedUnixNanos() > 0 && len(frame.Annexb) <= 2<<20 && unitree.IsH264Keyframe(frame.Annexb) {
		b.latest.Store(frame)
	}
}

func (o *LocalizationSearchOwner) BufferLocalizationVideo() func() {
	r := o.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	if o.checkLocked(true) != nil {
		return func() {}
	}
	buffer := &localizationVideoBuffer{}
	r.localizationVideo.Store(buffer)
	return func() { r.localizationVideo.CompareAndSwap(buffer, nil) }
}

func (o *LocalizationSearchOwner) BufferedLocalizationFrame(after time.Time) ([]byte, *SearchCameraView) {
	buffer := o.robot.localizationVideo.Load()
	if buffer == nil {
		return nil, nil
	}
	frame := buffer.latest.Load()
	if frame == nil {
		return nil, nil
	}
	view, err := o.LocalizationCameraView(frame.ReceivedUnixNanos, after)
	if err != nil || time.Since(view.CapturedAt()) > 1500*time.Millisecond {
		return nil, nil
	}
	return frame.Annexb, view
}
