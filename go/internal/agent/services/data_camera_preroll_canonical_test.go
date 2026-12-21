package services

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
)

// kernelStampedCamera makes the camera's frames carry a kernel capture time on
// CLOCK_MONOTONIC that is latency before the agent receives them, as a webcam's
// frames do, and gives the adapter the mapping of that clock onto the receipt
// clock: bootOffset ahead of it, as on a device that has been suspended.
func kernelStampedCamera(svc *VideoService, adapter *cameraDataAdapter, bootOffset, latency time.Duration) {
	capture := svc.captureV4L2
	svc.captureV4L2 = func(ctx context.Context, emit func([]byte, frameTimestamp) bool, path string, cfg v4l2CaptureConfig) error {
		return capture(ctx, func(frame []byte, stamp frameTimestamp) bool {
			_, receipt, _, _ := svc.receiptClock()
			stamp.nativeClock = "CLOCK_MONOTONIC_V4L2"
			stamp.nativeNs = receipt - bootOffset.Nanoseconds() - latency.Nanoseconds()
			return emit(frame, stamp)
		}, path, cfg)
	}
	adapter.monotonicMapping = func() (data.MonotonicMappingSample, error) {
		_, now, _, _ := svc.receiptClock()
		return data.MonotonicMappingSample{BootBeforeNanos: now, MonotonicNanos: now - bootOffset.Nanoseconds(), BootAfterNanos: now, OffsetLowerNanos: bootOffset.Nanoseconds(), OffsetUpperNanos: bootOffset.Nanoseconds()}, nil
	}
}

// A frame has one canonical time, whichever way it reached the episode: the
// time the kernel captured it. Pre-roll frames used to be given the time the
// agent received them and live frames their capture time, so that the index
// stepped back by the delivery latency where the pre-roll ended.
func TestCameraRecording_PreRollAndLiveFramesAreTimedByTheSameRule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const bootOffset, latency = 7 * time.Second, 33 * time.Millisecond
		svc, _ := recordedCamera(t)
		adapter := &cameraDataAdapter{video: svc}
		kernelStampedCamera(svc, adapter, bootOffset, latency)

		sources := []data.Source{exclusiveSource()}
		adapter.Arm("cam", 3*time.Second, sources)
		time.Sleep(2 * time.Second)
		session := recordingSession(t, svc, "cam")
		capture, err := adapter.Start(context.Background(), session, sources)
		if err != nil || capture == nil {
			t.Fatalf("the armed campaign's episode did not open: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
		if _, err := capture.Stop(context.Background()); err != nil {
			t.Fatalf("stopping the recording: %v", err)
		}

		indexes, _ := filepath.Glob(filepath.Join(session.Directory, "cameras", "*", "index.jsonl"))
		if len(indexes) != 1 {
			t.Fatalf("the episode holds %d camera index(es), want 1", len(indexes))
		}
		file, err := os.Open(indexes[0])
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		var preRoll, live int
		var previous cameraIndexRecord
		lines := bufio.NewScanner(file)
		for n := 0; lines.Scan(); n++ {
			var record cameraIndexRecord
			if err := json.Unmarshal(lines.Bytes(), &record); err != nil {
				t.Fatalf("index record %d: %v", n, err)
			}
			if record.AgentReceiptBootNanos <= session.RequestBootNanos {
				preRoll++
			} else {
				live++
			}
			captured := record.NativeTimestampNanos + bootOffset.Nanoseconds() - session.RequestBootNanos
			if record.CanonicalEpisodeNanos != captured {
				t.Errorf("index record %d (received %s after the trigger) has canonical time %s, want its capture time %s",
					n, time.Duration(record.AgentReceiptBootNanos-session.RequestBootNanos), time.Duration(record.CanonicalEpisodeNanos), time.Duration(captured))
			}
			if n > 0 && record.CanonicalEpisodeNanos < previous.CanonicalEpisodeNanos {
				t.Errorf("index record %d has canonical time %s, earlier than the %s of the record before it",
					n, time.Duration(record.CanonicalEpisodeNanos), time.Duration(previous.CanonicalEpisodeNanos))
			}
			previous = record
		}
		if preRoll == 0 || live == 0 {
			t.Fatalf("the index holds %d pre-roll and %d live record(s), want both", preRoll, live)
		}
	})
}
