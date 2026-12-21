package services

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/timesync"
)

// Hold the closing clock query, which precedes remux, checksum and publication.
// The opening query can run independently and is cancelled at capture stop.
func slowRollingService(t *testing.T, duration string) (*DataService, data.Campaign, func(), func()) {
	t.Helper()
	manager, err := data.NewManager(filepath.Join(t.TempDir(), "episodes"))
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	manager.SetConsensusProvider(func(ctx context.Context) (timesync.Consensus, error) {
		select {
		case <-ctx.Done():
			return timesync.Consensus{}, ctx.Err()
		case <-gate:
			return timesync.Consensus{}, errors.New("no consensus")
		}
	})
	s := NewDataService(manager)
	plan := strings.Replace(continuousCampaignYAML, "1h", duration, 1)
	plan = strings.Replace(plan, "buffer: 0s", "buffer: 5s", 1)
	campaign, err := manager.DeployCampaign([]byte(plan))
	if err != nil {
		t.Fatal(err)
	}
	stop := s.StartContinuousCampaigns(t.Context())
	t.Cleanup(func() { release(); stop() })
	return s, campaign, release, stop
}

func TestContinuousRotationCapturesWhilePreviousSegmentSeals(t *testing.T) {
	s, plan, release, stop := slowRollingService(t, "1h")
	first := waitForContinuousSession(t, s, "")
	record := func(name string) {
		t.Helper()
		state, err := s.manager.RecordCampaignApplication("test.input", data.ApplicationRecord{Version: 1, Type: "event", Name: name})
		if err != nil || state != "recorded" {
			t.Fatalf("%s: got %q, %v", name, state, err)
		}
	}
	record("before_boundary")
	done := make(chan struct{})
	go func() {
		s.rotateIfCurrent(plan.Name, plan.Revision, first)
		close(done)
	}()
	second := waitForContinuousSession(t, s, first)
	record("after_boundary")
	if queue, err := s.manager.EpisodesAwaitingUpload(); err != nil || len(queue) != 0 {
		t.Fatalf("unfinished episode reached the queue: %d episodes, %v", len(queue), err)
	}
	select {
	case <-done:
		t.Fatal("rotation completed before the closing clock check")
	default:
	}
	release()
	<-done
	s.rotateIfCurrent(plan.Name, plan.Revision, first)
	s.rotateIfCurrent(plan.Name, "superseded", second)
	if session, ok := s.manager.ActiveSession(plan.Name); !ok || session.ID != second {
		t.Fatal("a stale timer stopped the successor")
	}
	stop()
	queue, err := s.manager.EpisodesAwaitingUpload()
	if err != nil || len(queue) != 2 || queue[0].ID != first || queue[1].ID != second {
		t.Fatalf("expected the two segments in order: count %d, error %v", len(queue), err)
	}
	if queue[0].RequestBootNanos+queue[0].StoppedEpisodeNS > queue[1].RequestBootNanos {
		t.Fatal("the previous episode's stop timestamp overlapped the successor")
	}
	for i, m := range queue {
		_, issues, err := s.manager.Inspect(m.ID, true)
		if err != nil || len(issues) != 0 || m.Upload.State != "pending" || m.Upload.Destination != "wendy" ||
			m.Trigger.CampaignRevision != plan.Revision || m.State != "complete" {
			t.Fatalf("segment %s: state %q, upload %+v, issues %v, error %v", m.ID, m.State, m.Upload, issues, err)
		}
		f, _, err := s.manager.OpenFile(m.ID, "events.jsonl", 0)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(f)
		f.Close()
		// The first row is also in the second episode's explicit pre-roll.
		// Its successor can never be appended to the detached episode.
		if err != nil || strings.Count(string(b), "before_boundary") != 1 ||
			strings.Contains(string(b), "preroll_flushed") != (i == 1) ||
			strings.Contains(string(b), "after_boundary") != (i == 1) {
			t.Fatalf("segment %s mixed application records: %s (%v)", m.ID, b, err)
		}
	}
}

func TestContinuousRotationBoundsFinalizationAndJoinsOnShutdown(t *testing.T) {
	s, _, release, stop := slowRollingService(t, "80ms")
	first := waitForContinuousSession(t, s, "")
	second := waitForContinuousSession(t, s, first)
	waitForCampaignState(t, "the next rotation applying backpressure", func() bool {
		pending := s.manager.InProgress()
		return len(pending) == 2 && pending[0].State == data.EpisodeStateSealing && pending[1].State == data.EpisodeStateSealing
	})
	closed := make(chan struct{})
	go func() { stop(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("shutdown returned during a blocked seal")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown failed to join the finalizers")
	}
	queue, err := s.manager.EpisodesAwaitingUpload()
	if err != nil || len(queue) != 2 || queue[0].ID != first || queue[1].ID != second || len(s.manager.InProgress()) != 0 {
		t.Fatalf("expected two sealed segments and no successor, got %d completed, %d pending, %v",
			len(queue), len(s.manager.InProgress()), err)
	}
}

func TestContinuousRotationRefreshesROSWhileStillRecording(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, err := data.NewManager(filepath.Join(t.TempDir(), "episodes"))
		if err != nil {
			t.Fatal(err)
		}
		s := NewDataService(manager)
		runtime := newRecordingROS2Runtime(testSidecar())
		s.addAdapter(testAdapter(t, runtime))
		// Enumeration sees several topics, but none requested. They must
		// stay unrecorded even when the campaign rolls over.
		plan := strings.Replace(continuousCampaignYAML, "1h", "20s", 1)
		plan = strings.Replace(plan, "  - telemetry: true", "  - ros2: /missing", 1)
		if _, err := manager.DeployCampaign([]byte(plan)); err != nil {
			t.Fatal(err)
		}
		stop := s.StartContinuousCampaigns(t.Context())
		defer stop()
		synctest.Wait()
		first, ok := manager.ActiveSession("rolling")
		if !ok || runtime.enumerations() != 1 {
			t.Fatal("expected one initial graph listing and an active episode")
		}
		time.Sleep(17*time.Second + time.Millisecond)
		synctest.Wait()
		current, ok := manager.ActiveSession("rolling")
		if !ok || current.ID != first.ID || runtime.enumerations() != 2 {
			t.Fatal("the expired listing was not refreshed during capture")
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		next, ok := manager.ActiveSession("rolling")
		if !ok || next.ID == first.ID || runtime.enumerations() != 2 || len(runtime.recorded()) != 0 {
			t.Fatalf("rotation repeated discovery or opened an unrequested bag: %d listings, %v", runtime.enumerations(), runtime.recorded())
		}
	})
}

func TestContinuousRotationROSRefreshNeverOverridesLiveDiscovery(t *testing.T) {
	runtime := newRecordingROS2Runtime(testSidecar())
	ros := testAdapter(t, runtime)
	now := time.Now()
	ros.now = func() time.Time { return now }
	ros.refreshExpiredListings(t.Context())
	if runtime.enumerations() != 0 {
		t.Fatal("speculative listing probed a previously unknown sidecar")
	}
	ros.Discover(t.Context())
	ros.refreshExpiredListings(t.Context())
	if runtime.enumerations() != 1 {
		t.Fatal("refresh repeated an unexpired listing")
	}
	now = now.Add(ros2DiscoveryTTL)
	runtime.failListing(true)
	ros.refreshExpiredListings(t.Context())
	runtime.failListing(false)
	if got := ros.Discover(t.Context()); len(got) <= 1 || runtime.enumerations() != 3 {
		t.Fatal("speculative failure hid the live topics")
	}
	now = now.Add(ros2DiscoveryTTL)
	runtime.fakeROS2Runtime.execFn = func(ctx context.Context, opts ROS2ExecOptions, stdout, stderr io.Writer) (int, error) {
		ros.invalidateDiscovery()
		return runtime.exec(ctx, opts, stdout, stderr)
	}
	ros.refreshExpiredListings(t.Context())
	runtime.fakeROS2Runtime.execFn = runtime.exec
	ros.Discover(t.Context())
	if runtime.enumerations() != 5 {
		t.Fatal("a late speculative result resurrected an invalidated graph")
	}
	now = now.Add(ros2DiscoveryTTL)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime.fakeROS2Runtime.execFn = func(ctx context.Context, opts ROS2ExecOptions, stdout, stderr io.Writer) (int, error) {
		cancel()
		return runtime.exec(ctx, opts, stdout, stderr)
	}
	ros.refreshExpiredListings(ctx)
	runtime.fakeROS2Runtime.execFn = runtime.exec
	ros.Discover(t.Context())
	if runtime.enumerations() != 7 {
		t.Fatal("a cancelled listing was used by the next trigger")
	}
}

type rollingRuntime struct {
	*recordingROS2Runtime
	ensures  int
	verified string
}

func (r *rollingRuntime) EnsureROS2Sidecars(ctx context.Context) ([]ROS2Sidecar, error) {
	r.ensures++
	return r.recordingROS2Runtime.EnsureROS2Sidecars(ctx)
}

func (r *rollingRuntime) VerifyROS2SidecarNamed(_ context.Context, name string) error {
	r.verified = name
	return r.verifyErr
}

func TestContinuousRotationROSRefreshOnlyUsesExistingHelper(t *testing.T) {
	runtime := &rollingRuntime{recordingROS2Runtime: newRecordingROS2Runtime(testSidecar())}
	ros := testAdapter(t, runtime)
	now := time.Now()
	ros.now = func() time.Time { return now }
	ros.Discover(t.Context())
	now = now.Add(ros2DiscoveryTTL)
	runtime.verifyErr = errors.New("retired")
	ros.refreshExpiredListings(t.Context())
	if runtime.ensures != 1 || runtime.verified != testSidecar().Name || runtime.enumerations() != 1 {
		t.Fatal("refresh provisioned a helper or queried a retired one")
	}
	runtime.verifyErr = nil
	ros.refreshExpiredListings(t.Context())
	if runtime.ensures != 1 || runtime.enumerations() != 2 || len(runtime.recorded()) != 0 {
		t.Fatal("refresh did more than list topics on the known graph")
	}
}

func TestContinuousRotationHonorsExplicitDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, err := data.NewManager(filepath.Join(t.TempDir(), "episodes"))
		if err != nil {
			t.Fatal(err)
		}
		s := NewDataService(manager)
		plan := strings.Replace(continuousCampaignYAML, "1h", "20s\n  drain: 2s", 1)
		if _, err := manager.DeployCampaign([]byte(plan)); err != nil {
			t.Fatal(err)
		}
		stop := s.StartContinuousCampaigns(t.Context())
		defer stop()
		synctest.Wait()
		first, ok := manager.ActiveSession("rolling")
		if !ok {
			t.Fatal("no initial segment")
		}
		time.Sleep(21 * time.Second)
		synctest.Wait()
		if _, active := manager.ActiveSession("rolling"); active {
			t.Fatal("new capture opened inside the configured drain")
		}
		if state, err := manager.RecordCampaignApplication("test.input", data.ApplicationRecord{
			Version: 1, Type: "event", Name: "late_result",
		}); err != nil || state != "recorded" {
			t.Fatalf("drain lost a late application result: %s (%v)", state, err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		next, ok := manager.ActiveSession("rolling")
		if !ok || next.ID == first.ID {
			t.Fatal("new segment did not open after drain")
		}
		queue, err := manager.EpisodesAwaitingUpload()
		if err != nil || len(queue) != 1 || queue[0].ID != first.ID {
			t.Fatalf("expected the preceding segment to seal after the drain: %d completed, %v", len(queue), err)
		}
	})
}

func TestContinuousRotationCameraInventoryOmitsLibcameraButRechecksReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scans, calls := 0, 0
		probes := make(map[string]int)
		video := &VideoService{
			globDevices: func() ([]string, error) {
				scans++
				return []string{"/dev/video0", "/dev/video96", "/dev/video97"}, nil
			},
			readDeviceName: func(name string) (string, error) { return name, nil },
			hasVideoCapture: func(path string) bool {
				probes[path]++
				return scans == 1 || path != "/dev/video97"
			},
			classifyTransport: func(name string) (camera.Transport, string) {
				if name == "video0" {
					return camera.TransportUSB, "uvcvideo"
				}
				return camera.TransportUnknown, "v4l2loopback"
			},
			enumerateLibcamera: func(context.Context) (map[string]string, error) {
				calls++
				time.Sleep(time.Second) // cam --list timeout
				return nil, nil
			},
		}
		manager, err := data.NewManager(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		manager.SetSourceProvider(newCameraDataAdapter(video).Discover)
		plan, err := data.ParseCampaign([]byte(strings.Replace(continuousCampaignYAML, "telemetry: true", "camera: \"*\"", 1)))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		ids, _, _, _, err := manager.ResolveCampaignSourcesDegrading(t.Context(), plan)
		if err != nil {
			t.Fatal(err)
		}
		episode, err := manager.Start(data.StartOptions{ContinuousCampaign: true, Sources: ids})
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Stop(data.AdHocEpisodeKey)
		if delay := time.Since(start); delay >= time.Second || calls != 0 {
			t.Errorf("unused libcamera enrichment cost %s in %d calls", delay, calls)
		}
		if scans != 2 || len(probes) != 3 || probes["/dev/video0"] != 2 || probes["/dev/video96"] != 2 || probes["/dev/video97"] != 2 {
			t.Fatalf("expected both source validation passes, got %d inventories, probes %v", scans, probes)
		}
		for _, stat := range episode.Sources {
			if stat.Source.ID == "v4l2:/dev/video97" && stat.DropAccounting == data.DropAccountingSourceAbsent {
				return
			}
		}
		t.Fatal("camera that lost capture capability was not marked absent")
	})
}

func TestContinuousRotationPreparesExistingEpisodesBeforeTheNextStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, err := data.NewManager(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Start(data.StartOptions{Sources: []string{"applications"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Stop(data.AdHocEpisodeKey); err != nil {
			t.Fatal(err)
		}
		s := NewDataService(manager)
		plan := strings.Replace(continuousCampaignYAML, "1h", "20s", 1)
		if _, err := manager.DeployCampaign([]byte(plan)); err != nil {
			t.Fatal(err)
		}
		manager.SetSourceProvider(func(context.Context) []data.Source {
			time.Sleep(300 * time.Millisecond)
			return nil
		})
		var slowStarts []string
		manager.SetWarnLogger(func(message string) {
			if strings.Contains(message, "slow continuous recording start") {
				slowStarts = append(slowStarts, message)
			}
		})
		stop := s.StartContinuousCampaigns(t.Context())
		defer stop()
		time.Sleep(22 * time.Second)
		synctest.Wait()
		if len(slowStarts) != 2 || !strings.Contains(slowStarts[0], "0 prepared") ||
			!strings.Contains(slowStarts[1], "1 prepared") ||
			!strings.Contains(slowStarts[1], "source resolution 300ms") ||
			!strings.Contains(slowStarts[1], "source recheck 300ms") {
			t.Fatalf("expected the next start to reuse one sealed measurement and both readiness passes, got %v", slowStarts)
		}
	})
}
