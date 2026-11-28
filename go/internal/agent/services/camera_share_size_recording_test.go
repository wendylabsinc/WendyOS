package services

// Tests for a recording that names no size on a camera an app shares at a
// stated size: when its capture is restarted for the app's node, and what its
// episode says then.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// szRecording is a recording that names no parameters, on a camera whose
// newest capture is fed a frame every two milliseconds.
func szRecording(t *testing.T, svc *VideoService, fp *fakeProducers) (runningDataCapture, string) {
	t.Helper()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
				if fp.count() > 0 {
					fp.hub(fp.count() - 1).produce(testH264Frame(testRAUFrame))
				}
			}
		}
	}()
	_, origin, _, err := data.CaptureReceipt()
	if err != nil {
		t.Fatal(err)
	}
	session := data.CaptureSession{Directory: t.TempDir(), RequestBootNanos: origin}
	source := data.Source{ID: "v4l2:/dev/video0", Kind: "camera", Detail: "USB Cam"}
	capture, err := (&cameraDataAdapter{video: svc}).startOne(context.Background(), session, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	return capture, filepath.Join(session.Directory, "cameras", safeCaptureName(source.ID))
}

func szRecordedSampleIDs(t *testing.T, dir string) []uint64 {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(dir, "index.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var ids []uint64
	for _, line := range bytes.Split(bytes.TrimSpace(contents), []byte("\n")) {
		var record cameraIndexRecord
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("index line %q: %v", line, err)
		}
		ids = append(ids, record.SampleID)
	}
	return ids
}

func szRecordingService(t *testing.T) (*VideoService, *fakeProducers) {
	t.Helper()
	svc := newTestVideoService(
		func() ([]string, error) { return []string{"/dev/video0"}, nil },
		func(string) (string, error) { return "USB Cam", nil },
	)
	return svc, installFakeProducers(svc)
}

// The capture ran at the size it chose before the app's node at a stated size
// was first read, so the camera has to start again at that size. The episode
// says that an app's node did it and at which size the recording goes on,
// counts the break, and its frame numbers go on.
func TestRecording_ARestartForANodeAtAStatedSizeIsSaidAndCounted(t *testing.T) {
	const path = "/dev/video0"
	svc, fp := szRecordingService(t)
	ctx := context.Background()
	capture, dir := szRecording(t, svc, fp)
	waitUntil(t, "the recording has a frame before the app's node is read", func() bool { return fp.count() == 1 && hubSubscriberCount(fp.hub(0)) == 1 })
	time.Sleep(20 * time.Millisecond)

	mode := szFullModes[appconfig.CameraFormatPixels]
	szShareForTest(svc, path, mode, "cv-a")
	share, err := svc.joinHubForShare(ctx, path, 0, mode, noPreset)
	if err != nil {
		t.Fatal(err)
	}
	defer share.Leave()
	waitUntil(t, "the recording has reattached to the capture at the stated size", func() bool { return fp.count() == 2 && hubSubscriberCount(fp.hub(1)) == 2 })
	time.Sleep(20 * time.Millisecond)

	results, err := capture.Stop(ctx)
	if err != nil || len(results) != 1 {
		t.Fatalf("results = %d, err = %v", len(results), err)
	}
	const said = "the camera's producer was restarted at 1920x1080 because an app started reading its camera node, which is made at that stated size; " +
		"this capture reattached and continues in a new segment at 1920x1080"
	if detail := results[0].SourceDetail; !strings.Contains(detail, said) || strings.Contains(detail, "another episode's explicit capture parameters") {
		t.Errorf("the episode says %q\nwant it to say %q, and nothing of another episode", detail, said)
	}
	if results[0].Discontinuities != 1 {
		t.Errorf("discontinuities = %d, want the restart counted once", results[0].Discontinuities)
	}
	ids := szRecordedSampleIDs(t, dir)
	if len(ids) < 2 {
		t.Fatalf("recorded sample IDs = %v, want frames from before and after the restart", ids)
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Fatalf("recorded sample IDs go back across the restart: %v", ids)
		}
	}
}

// A capture that is already at the app's stated size is not restarted: not
// when the recording started it, and not when the app's node is read again.
func TestRecording_ACaptureAlreadyAtTheStatedSizeIsNotRestartedForANode(t *testing.T) {
	const path = "/dev/video0"
	svc, fp := szRecordingService(t)
	ctx := context.Background()
	mode := szFullModes[appconfig.CameraFormatPixels]
	szShareForTest(svc, path, mode, "cv-a")

	capture, _ := szRecording(t, svc, fp)
	waitUntil(t, "the recording has started the camera", func() bool { return fp.count() == 1 })
	if req := fp.request(0); req.GetWidth() != 1920 || req.GetHeight() != 1080 {
		t.Fatalf("the recording started the camera with %dx%d, want the size the camera is shared at", req.GetWidth(), req.GetHeight())
	}
	for start := 1; start <= 3; start++ {
		share, err := svc.joinHubForShare(ctx, path, 0, mode, noPreset)
		if err != nil {
			t.Fatalf("start %d of the app's read: %v", start, err)
		}
		time.Sleep(10 * time.Millisecond)
		share.Leave()
	}
	if fp.count() != 1 || fp.hub(0).wasRestarted() {
		t.Fatalf("the app's reads restarted the camera: %d captures", fp.count())
	}
	results, err := capture.Stop(ctx)
	if err != nil || len(results) != 1 {
		t.Fatalf("results = %d, err = %v", len(results), err)
	}
	if detail := results[0].SourceDetail; strings.Contains(detail, "restarted") || strings.Contains(detail, "different parameters") || results[0].Discontinuities != 0 {
		t.Errorf("the episode of a recording that was not restarted says %q, with %d discontinuities", detail, results[0].Discontinuities)
	}
}
