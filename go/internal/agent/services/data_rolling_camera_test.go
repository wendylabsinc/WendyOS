package services

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
)

func completedRollingCamera(id string, stop func()) *cameraCapture {
	done := make(chan struct{})
	close(done)
	return &cameraCapture{cancel: stop, done: done, result: data.CaptureResult{SourceID: id, Count: 1}}
}

func TestRollingCameraStartsBoundedAndIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sources := []data.Source{
			{ID: "v4l2:/dev/video0"},
			{ID: "v4l2:/dev/video96"},
			{ID: "v4l2:/dev/video97"},
			{ID: "v4l2:/dev/video97"},
			{ID: "v4l2:/dev/video98", Capture: &data.SourceCapture{Store: data.CaptureStoreDetections}},
			{ID: "go2:front"},
			{ID: "ros2:/light"},
			{ID: "ipcamera:32"},
			{ID: "v4l2:/dev/video1"},
		}
		start := time.Now()
		var stops atomic.Int32
		group, err := startRollingCameras(t.Context(), data.CaptureSession{ContinueOnSourceError: true}, sources,
			func(_ context.Context, session data.CaptureSession, s data.Source, id uint32) (*cameraCapture, error) {
				if !session.ContinueOnSourceError {
					t.Error("lost rolling session")
				}
				if id == 0 {
					time.Sleep(3 * time.Second)
					return nil, errors.New("no keyframe")
				}
				// The fifth selected feed must wait for one slot, not the slowest camera.
				want := time.Duration(0)
				if id == 1 {
					want = time.Second
				}
				if elapsed := time.Since(start); elapsed != want {
					t.Errorf("camera %s started at %v, want %v", s.ID, elapsed, want)
				}
				time.Sleep(time.Second)
				return completedRollingCamera(s.ID, func() { stops.Add(1) }), nil
			})
		if err != nil || group == nil {
			t.Fatalf("group=%v, err=%v", group, err)
		}
		if elapsed := time.Since(start); elapsed != 3*time.Second {
			t.Fatalf("opening cameras took %v", elapsed)
		}
		results, err := group.Stop(t.Context())
		if err != nil || len(results) != 5 || stops.Load() != 4 {
			t.Fatalf("results=%v stops=%d err=%v", results, stops.Load(), err)
		}
		if results[0].DropAccounting != data.DropAccountingSourceAbsent || results[0].SourceID != sources[0].ID {
			t.Fatal("missing failure for slow camera")
		}
		// Preserve the usual reverse subscription order regardless of readiness.
		for i, id := range []string{"v4l2:/dev/video1", "ipcamera:32", "v4l2:/dev/video97", "v4l2:/dev/video96"} {
			if results[i+1].SourceID != id || results[i+1].Count != 1 {
				t.Fatalf("wrong result at %d: %+v", i+1, results[i+1])
			}
		}
	})
}

func TestRollingCameraCancellationReleasesStartedSources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var stopped atomic.Int32
		sources := []data.Source{{ID: "v4l2:/dev/video0"}, {ID: "v4l2:/dev/video96"}}
		group, err := startRollingCameras(ctx, data.CaptureSession{}, sources, func(ctx context.Context, _ data.CaptureSession, s data.Source, id uint32) (*cameraCapture, error) {
			if id == 0 {
				time.Sleep(time.Second)
				cancel()
				return nil, ctx.Err()
			}
			return completedRollingCamera(s.ID, func() { stopped.Add(1) }), nil
		})
		if group != nil || !errors.Is(err, context.Canceled) || stopped.Load() != 1 {
			t.Fatalf("group=%v stopped=%d err=%v", group, stopped.Load(), err)
		}
	})
}

func TestSensorLinkDerivedKeyframeInterval(t *testing.T) {
	for _, tc := range []struct {
		path     string
		fps      uint32
		interval int
	}{
		{"/dev/video97", 30, 2}, {"/dev/video96", 0, 2}, {"/dev/video96", 2, 1}, {"/dev/video0", 30, 15},
	} {
		layer, err := newDerivedLayer(derivedLayerConfig{
			device: tc.path, format: videoCodecMJPEG, width: 640, height: 480, framerate: tc.fps,
			available: map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "x264enc": true},
		})
		if err != nil {
			t.Fatal(err)
		}
		args := layer.pipelineArgs(pipelineShape{encode: true})
		if !slices.Contains(args, fmt.Sprintf("key-int-max=%d", tc.interval)) {
			t.Errorf("%s at %d fps, want keyframe interval %d: %v", tc.path, tc.fps, tc.interval, args)
		}
		if isSensorLinkCameraPath(tc.path) {
			layer.observedFrameRate = func(context.Context) uint32 { return 0 }
			if got := layer.keyframeInterval(t.Context()); got != tc.interval {
				t.Errorf("missing arrival timing: got %d, want %d", got, tc.interval)
			}
			layer.observedFrameRate = func(context.Context) uint32 { return 10 }
			if got, want := layer.keyframeInterval(t.Context()), keyframeIntervalFrames(min(layer.framerate, 10)); got != want {
				t.Errorf("measured SensorLink rate: got %d, want %d", got, want)
			}
		}
	}
}
