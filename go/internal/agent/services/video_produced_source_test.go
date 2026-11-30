package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func nothingIsProduced(svc *VideoService) bool {
	svc.producedMu.Lock()
	defer svc.producedMu.Unlock()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	for key := range svc.hubs {
		if strings.HasPrefix(key, producedHubKeyPrefix) {
			return false
		}
	}
	return len(svc.produced) == 0
}

// A produced source reaches its hub as the source's own frames, each with
// the time and number its maker gave it, and is gone when it is removed.
func TestProducedSourceIsCapturedAsItsOwnFramesUntilRemoved(t *testing.T) {
	fakeGStreamer(t, 0, derivedLayerElements...)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	svc := NewVideoService(ctx, zap.NewNop(), nil)
	defer svc.Shutdown()

	key, source, remove, err := svc.addProducedSource(testThermalTopic)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := svc.addProducedSource(testThermalTopic); err == nil {
		t.Fatal("one name made two sources")
	}
	if source.wanted() {
		t.Fatal("a source nothing captures says its pictures are wanted")
	}
	taken := time.Now()
	picture, err := sensorPictureFrame(ros2sensor.Message{Grid: testGrid, Values: gridValues(testGrid, 1, 1, 0, 0)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	published := make(chan struct{})
	go func() {
		defer close(published)
		for number := uint32(1); ctx.Err() == nil; number++ {
			frame := picture
			frame.taken, frame.number = taken.Add(time.Duration(number)*time.Second), number
			source.publish(frame)
			select {
			case <-source.gone:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()

	hub, id, frames, err := svc.joinHubKind(ctx, key, &agentpb.StreamVideoRequest{}, nativeFrames, noPreset)
	if err != nil {
		t.Fatalf("joining the produced source's hub: %v", err)
	}
	frame := waitForFrame(t, frames, "the source's own frame")
	if frame.codec != videoCodecMJPEG || !frame.native || !frame.auAligned || frame.sampleID == 0 || !frame.sequenceValid || frame.sequence == 0 {
		t.Fatalf("frame codec=%d native=%v whole=%v sample=%d sequence=%d/%v", int32(frame.codec), frame.native, frame.auAligned, frame.sampleID, frame.sequence, frame.sequenceValid)
	}
	if want := taken.Add(time.Duration(frame.sequence) * time.Second).UnixNano(); frame.tsNs != uint64(want) || frame.nativeClock != producedFrameClock || !capturedOnMonotonicClock(frame.nativeClock) {
		t.Fatalf("frame %d is timed %d on %s, want its maker's %d on %s", frame.sequence, frame.tsNs, frame.nativeClock, want, producedFrameClock)
	}
	// Its capture time is on the monotonic clock, near now, and two frames
	// are exactly as far apart there as their maker placed them.
	later := waitForFrame(t, frames, "a later frame of the source")
	placedApart := time.Duration(later.sequence-frame.sequence) * time.Second
	if apart := time.Duration(later.nativeNs - frame.nativeNs); later.sequence <= frame.sequence || apart != placedApart {
		t.Fatalf("frames %d and %d are %s apart on the monotonic clock, want the %s their maker placed them apart", frame.sequence, later.sequence, apart, placedApart)
	}
	if ahead := time.Duration(frame.nativeNs - monotonicNs()); ahead < 0 || ahead > time.Duration(frame.sequence)*time.Second {
		t.Fatalf("frame %d placed %ds after the test began is %s ahead of the monotonic clock", frame.sequence, frame.sequence, ahead)
	}

	remove()
	<-published
	waitUntil(t, "the removed source's hub to end", func() bool {
		select {
		case <-hub.done:
			return true
		default:
			return false
		}
	})
	hub.unsubscribe(id)
	if !nothingIsProduced(svc) {
		t.Fatal("a removed source is still produced or captured")
	}
	// The key names nothing again: a join is told so rather than left waiting.
	hub, id, frames, err = svc.joinHubKind(ctx, key, &agentpb.StreamVideoRequest{}, nativeFrames, noPreset)
	if err == nil {
		for range frames {
		}
		err = hub.subscriberErr(id)
		if err == nil {
			hub.mu.Lock()
			err = hub.err
			hub.mu.Unlock()
		}
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("joining a removed source = %v, want NotFound", err)
	}
}
