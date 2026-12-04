package twinrobot

import (
	"bytes"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func TestBufferedLocalizationWithBlockedFloor(t *testing.T) {
	r, commands := readySiteRobot()
	r.observed.FloorFault = "no observed clear floor"
	owner, err := r.BeginLocalizationSearch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	release := owner.BufferLocalizationVideo()
	now := time.Now()
	key := []byte{0, 0, 1, 0x65, 0x80}
	buffer := r.localizationVideo.Load()
	buffer.capture(&pb.UnitreeVideoFrame{Annexb: key, ReceivedUnixNanos: now.UnixNano()})
	buffer.capture(&pb.UnitreeVideoFrame{Annexb: []byte{0, 0, 1, 0x41, 0x80}, ReceivedUnixNanos: now.Add(time.Millisecond).UnixNano()})
	data, view := owner.BufferedLocalizationFrame(now.Add(-time.Second))
	if !bytes.Equal(data, key) || view == nil || !view.CapturedAt().Equal(now) {
		t.Fatal("lost stationary keyframe or capture time")
	}
	if _, old := owner.BufferedLocalizationFrame(now); old != nil {
		t.Fatal("used frame from before this viewpoint")
	}
	if _, err := owner.SearchCameraView(now.UnixNano(), now.Add(-time.Second)); err == nil {
		t.Fatal("stationary localization enabled an object search")
	}
	if _, err := owner.FinishSearchCameraView(view, [4]float64{0.1, 0.1, 0.3, 0.3}); err == nil {
		t.Fatal("localization completed an object search")
	}
	r.observed.Pose.Yaw += .1
	if owner.CheckSearchCameraView(view) == nil {
		t.Fatal("reused a view after a turn")
	}
	release()
	if data, _ := owner.BufferedLocalizationFrame(now.Add(-time.Second)); data != nil || len(commands.commands) != 0 {
		t.Fatal("retained a frame or issued a motion command")
	}
}

func TestViewerCameraPairsNativeVideoWithoutRenewingControl(t *testing.T) {
	r, commands := readySiteRobot()
	camera, release := r.BeginViewerCamera()
	defer release()
	lease := r.heartbeat
	now := time.Now()
	key := []byte{0, 0, 1, 0x65, 0x80}
	r.localizationVideo.Load().capture(&pb.UnitreeVideoFrame{Annexb: key, ReceivedUnixNanos: now.UnixNano()})
	data, view := camera.BufferedLocalizationFrame(now.Add(-time.Second))
	if !bytes.Equal(data, key) || view == nil || camera.CheckSearchCameraView(view) != nil {
		t.Fatal("native camera evidence unavailable")
	}
	camera.Status()
	if !r.heartbeat.Equal(lease) || len(commands.commands) != 0 {
		t.Fatal("camera read changed operator control")
	}
	r.commandSequence++
	if camera.CheckSearchCameraView(view) == nil {
		t.Fatal("accepted a frame from a superseded command")
	}
	r.moving = true
	if _, view := camera.BufferedLocalizationFrame(now.Add(-time.Second)); view != nil {
		t.Fatal("paired a frame while moving")
	}
}
