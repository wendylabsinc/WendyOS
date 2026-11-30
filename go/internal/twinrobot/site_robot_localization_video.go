package twinrobot

import (
	"errors"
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
	return r.bufferLocalizationVideo()
}

func (r *SiteRobot) bufferLocalizationVideo() func() {
	buffer := &localizationVideoBuffer{}
	r.localizationVideo.Store(buffer)
	return func() { r.localizationVideo.CompareAndSwap(buffer, nil) }
}

func (o *LocalizationSearchOwner) BufferedLocalizationFrame(after time.Time) ([]byte, *SearchCameraView) {
	return o.robot.bufferedLocalizationFrame(after, o.LocalizationCameraView)
}

func (r *SiteRobot) bufferedLocalizationFrame(after time.Time, pair func(int64, time.Time) (*SearchCameraView, error)) ([]byte, *SearchCameraView) {
	buffer := r.localizationVideo.Load()
	if buffer == nil {
		return nil, nil
	}
	frame := buffer.latest.Load()
	if frame == nil {
		return nil, nil
	}
	view, err := pair(frame.ReceivedUnixNanos, after)
	if err != nil || time.Since(view.CapturedAt()) > 1500*time.Millisecond {
		return nil, nil
	}
	return frame.Annexb, view
}

// ViewerCamera reads the same video subscription as headless discovery. It
// checks the viewer's command sequence without renewing its movement lease.
type ViewerCamera struct{ robot *SiteRobot }

func (r *SiteRobot) BeginViewerCamera() (*ViewerCamera, func()) {
	return &ViewerCamera{robot: r}, r.bufferLocalizationVideo()
}

func (v *ViewerCamera) Status() SiteRobotSnapshot { return v.robot.Status() }

func (v *ViewerCamera) Check() error {
	v.robot.mu.Lock()
	defer v.robot.mu.Unlock()
	return v.checkLocked()
}

func (v *ViewerCamera) checkLocked() error {
	r := v.robot
	if r.closed || r.ctx.Err() != nil || r.streamDisconnected || r.moving || r.stopUnconfirmed || r.intentActive {
		return errors.New("Go2 needs fresh stationary observations for camera matching")
	}
	return nil
}

func (v *ViewerCamera) BufferedLocalizationFrame(after time.Time) ([]byte, *SearchCameraView) {
	return v.robot.bufferedLocalizationFrame(after, v.LocalizationCameraView)
}

func (v *ViewerCamera) LocalizationCameraView(received int64, after time.Time) (*SearchCameraView, error) {
	r := v.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := v.checkLocked(); err != nil {
		return nil, err
	}
	return r.searchCameraViewLocked(received, after, true, r.commandSequence)
}

func (v *ViewerCamera) CheckSearchCameraView(view *SearchCameraView) error {
	r := v.robot
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := v.checkLocked(); err != nil {
		return err
	}
	return r.checkCameraPoseLocked(view, r.commandSequence)
}
