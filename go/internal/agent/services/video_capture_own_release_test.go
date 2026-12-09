package services

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// pipeWireHasTheCamera makes the service find the camera's node in PipeWire, so
// a capture that takes the camera to be held by another client goes on to
// capture through PipeWire. No GStreamer is found, so that capture ends at
// once: the agent's PipeWire client has come and gone, which is all these
// tests need of it. Call it outside a synctest bubble.
func pipeWireHasTheCamera(t *testing.T) func(svc *VideoService) (lookups *atomic.Int32) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	prevDirs := gstFallbackDirs
	gstFallbackDirs = nil
	t.Cleanup(func() { gstFallbackDirs = prevDirs })
	return func(svc *VideoService) *atomic.Int32 {
		lookups := new(atomic.Int32)
		svc.findCameraSource = func(context.Context, string) (uint64, bool) {
			lookups.Add(1)
			return 7, true
		}
		return lookups
	}
}

// wirePlumberSuspendsAfter is how long PipeWire keeps a camera open after its
// last client has left, by WirePlumber's default.
const wirePlumberSuspendsAfter = 5 * time.Second

// One capture start is refused the camera and captures through PipeWire, as
// 20:13:20 on the device. PipeWire then has the camera for the agent until it
// suspends the node. The start that follows 1.6 s later is refused by that,
// and is not taken for another client's doing: it gets the camera's own frames
// once PipeWire has let go, without a second capture through PipeWire to keep
// it there.
func TestJoinHubForShare_ACameraPipeWireKeepsForTheAgentIsNotTakenForAnotherClients(t *testing.T) {
	findInPipeWire := pipeWireHasTheCamera(t)
	synctest.Test(t, func(t *testing.T) {
		svc, device, _ := exclusiveCamera(t)
		lookups := findInPipeWire(svc)

		device.heldByAnotherProcess.Store(true)
		refused := joinExclusiveCamera(t, svc, exclusiveCameraPath)
		if !channelClosesWithin(refused.Frames(), 10*time.Second) {
			t.Fatal("the capture of a camera with no GStreamer to read it through PipeWire did not end")
		}
		if n := lookups.Load(); n != 1 {
			t.Fatalf("the refused start looked the camera up in PipeWire %d time(s), want once", n)
		}
		clientLeft := time.Now()

		time.Sleep(1600 * time.Millisecond)
		next := joinExclusiveCamera(t, svc, exclusiveCameraPath)
		time.Sleep(time.Until(clientLeft.Add(wirePlumberSuspendsAfter)))
		synctest.Wait()
		if n := lookups.Load(); n != 1 {
			t.Fatalf("while PipeWire still had the camera for the agent, the next start looked it up in PipeWire again (%d lookups): it took PipeWire for another client", n)
		}
		if !channelStillOpen(next.Frames()) {
			t.Fatalf("while PipeWire still had the camera for the agent, the next reader's capture ended with: %v", next.Err())
		}

		device.heldByAnotherProcess.Store(false)
		ownFrameFrom(t, next, "the reader that started while PipeWire still had the camera")
		if n := lookups.Load(); n != 1 {
			t.Fatalf("the camera was looked up in PipeWire %d time(s), want only by the start that was refused first", n)
		}
	})
}

// The wait is bounded: a camera that stays busy past the time PipeWire keeps
// it for the agent is held by another client, and is captured through PipeWire
// again.
func TestJoinHubForShare_ACameraStillBusyOncePipeWireWouldHaveLetGoIsAnotherClients(t *testing.T) {
	findInPipeWire := pipeWireHasTheCamera(t)
	synctest.Test(t, func(t *testing.T) {
		svc, device, _ := exclusiveCamera(t)
		lookups := findInPipeWire(svc)

		device.heldByAnotherProcess.Store(true)
		refused := joinExclusiveCamera(t, svc, exclusiveCameraPath)
		if !channelClosesWithin(refused.Frames(), 10*time.Second) {
			t.Fatal("the first capture did not end")
		}

		next := joinExclusiveCamera(t, svc, exclusiveCameraPath)
		if !channelClosesWithin(next.Frames(), pipeWireRelease+time.Second) {
			t.Fatalf("a camera another client holds was still waited for %v after the agent's PipeWire client left", pipeWireRelease+time.Second)
		}
		if err := next.Err(); !isCameraInUse(err) {
			t.Fatalf("the capture ended with %v, want the camera reported as in use", err)
		}
		if n := lookups.Load(); n != 2 {
			t.Fatalf("the camera was looked up in PipeWire %d time(s), want once by each start", n)
		}
	})
}

// A start refused the camera a moment after the agent's own capture of it
// returned is made again, not handed to PipeWire as another client's camera.
func TestJoinHubForShare_ACameraBusyJustAfterTheAgentsOwnCaptureIsAskedForAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, device, pipeWireLookups := exclusiveCamera(t)

		first := joinExclusiveCamera(t, svc, exclusiveCameraPath)
		ownFrameFrom(t, first, "the first reader")
		first.Leave()
		device.close()
		synctest.Wait()

		device.heldByAnotherProcess.Store(true)
		second := joinExclusiveCamera(t, svc, exclusiveCameraPath)
		time.Sleep(600 * time.Millisecond)
		device.heldByAnotherProcess.Store(false)

		ownFrameFrom(t, second, "the reader refused the camera just after the agent's own capture")
		if n := pipeWireLookups.Load(); n != 0 {
			t.Fatalf("the camera was looked up in PipeWire %d time(s), as another client's; only the agent had held it a moment before", n)
		}
	})
}
