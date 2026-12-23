package services

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const continuousCampaignYAML = `version: 1
name: rolling
sources:
  - telemetry: true
capture:
  mode: continuous
  buffer: 0s
  after_trigger: 1h
upload:
  when: always
  destination: wendy
export:
  annotation: cvat
`

func continuousService(t *testing.T, root string) (*DataService, func()) {
	t.Helper()
	manager, err := data.NewManager(filepath.Join(root, "episodes"))
	if err != nil {
		t.Fatal(err)
	}
	s := NewDataService(manager)
	stop := s.StartContinuousCampaigns(t.Context())
	t.Cleanup(stop)
	return s, stop
}

func waitForContinuousSession(t *testing.T, s *DataService, previous string) string {
	t.Helper()
	var id string
	waitForCampaignState(t, "a new rolling segment", func() bool {
		session, active := s.manager.ActiveSession("rolling")
		id = session.ID
		return active && id != previous
	})
	return id
}

func TestContinuousCampaignRotatesAndQueues(t *testing.T) {
	s, stop := continuousService(t, t.TempDir())
	campaign := mustDeploy(t, s, strings.Replace(continuousCampaignYAML, "1h", "75ms", 1))
	_, err := s.CampaignTrigger(t.Context(), &agentpbv2.DataCampaignTriggerRequest{Name: "rolling"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("manual trigger = %v, want FailedPrecondition", err)
	}

	var queue []data.Manifest
	waitForCampaignState(t, "two automatically queued uploads", func() bool {
		queue, err = s.manager.EpisodesAwaitingUpload()
		return err == nil && len(queue) >= 2
	})
	if queue[0].ID == queue[1].ID || queue[0].RequestBootNanos+queue[0].StoppedEpisodeNS > queue[1].RequestBootNanos {
		t.Fatalf("rolling segments repeated or overlapped: %v, %v", queue[0].ID, queue[1].ID)
	}
	for _, m := range queue[:2] {
		if m.State != "complete" || m.Trigger.CampaignRevision != campaign.GetRevision() || m.Trigger.Expression != "continuous" || m.Upload.State != "pending" || m.Upload.Destination != "wendy" {
			t.Fatalf("bad segment %s: state %s, trigger %+v, upload %+v", m.ID, m.State, m.Trigger, m.Upload)
		}
	}
	stop()
	if _, active := s.manager.ActiveSession("rolling"); active {
		t.Fatal("shutdown left a rolling segment open")
	}
}

func TestContinuousCampaignResumesRevisionAndStopsOnDisarmOrRemoval(t *testing.T) {
	root := t.TempDir()
	first, shutdown := continuousService(t, root)
	mustDeploy(t, first, continuousCampaignYAML)
	firstID := waitForContinuousSession(t, first, "")
	shutdown()

	service, shutdown := continuousService(t, root)
	restoredID := waitForContinuousSession(t, service, firstID)
	redeployed := mustDeploy(t, service, strings.Replace(continuousCampaignYAML, "1h", "2h", 1))
	nextID := waitForContinuousSession(t, service, restoredID)

	response, err := service.CampaignDisarm(t.Context(), &agentpbv2.DataCampaignDisarmRequest{Name: "rolling"})
	if err != nil || !response.GetChanged() || response.GetRecording() != nil {
		t.Fatalf("disarm returned %+v, %v", response, err)
	}
	m, _, err := service.manager.Inspect(nextID, false)
	if err != nil || m.State != "complete" || m.Trigger.CampaignRevision != redeployed.GetRevision() {
		t.Fatalf("disarmed segment %s: revision %q, state %q, err %v", nextID, m.Trigger.CampaignRevision, m.State, err)
	}
	shutdown()

	service, _ = continuousService(t, root)
	if _, active := service.manager.ActiveSession("rolling"); active {
		t.Fatal("a disarmed campaign resumed at startup")
	}
	if _, err := service.CampaignArm(t.Context(), &agentpbv2.DataCampaignArmRequest{Name: "rolling"}); err != nil {
		t.Fatal(err)
	}
	rearmedID := waitForContinuousSession(t, service, nextID)
	removed, err := service.CampaignRemove(t.Context(), &agentpbv2.DataCampaignRemoveRequest{Name: "rolling", Force: true})
	if err != nil || removed.GetSealed().GetId() != rearmedID {
		t.Fatalf("forced remove returned %+v, %v", removed, err)
	}
	// Replaying a delayed notification cannot recreate the removed worker.
	service.reconcileContinuousCampaign("rolling")
	service.continuous.mu.Lock()
	defer service.continuous.mu.Unlock()
	if _, present := service.continuous.jobs["rolling"]; present {
		t.Fatal("removed campaign still has a worker")
	}
}

func TestContinuousCampaignLeavesTriggeredPlansIdle(t *testing.T) {
	service, _ := continuousService(t, t.TempDir())
	mustDeploy(t, service, recordingCampaignYAML)
	service.continuous.mu.Lock()
	defer service.continuous.mu.Unlock()
	if len(service.continuous.jobs) != 0 {
		t.Fatal("a triggered campaign got a rolling worker")
	}
}

func TestContinuousCampaignRetriesAfterStorageRecovers(t *testing.T) {
	service, _ := continuousService(t, t.TempDir())
	service.manager.SetQuota(0, math.MaxInt64)
	retrying := make(chan struct{}, 1)
	service.manager.SetWarnLogger(func(message string) {
		if strings.Contains(message, "starting continuous campaign") {
			select {
			case retrying <- struct{}{}:
			default:
			}
		}
	})
	mustDeploy(t, service, continuousCampaignYAML)
	select {
	case <-retrying:
	case <-time.After(5 * time.Second):
		t.Fatal("campaign did not report a failed start")
	}
	service.manager.SetQuota(0, 0)
	waitForContinuousSession(t, service, "")
}
