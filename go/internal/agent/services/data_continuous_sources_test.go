package services

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/inference"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type watchRollingSources struct {
	started chan []data.Source
}

// Restore the same wildcard plan used by the home gateway alongside a live
// paired camera. Verify the complete upload over an in-memory gRPC transport.
func TestContinuousCampaignUploadExcludesGo2Presence(t *testing.T) {
	s, factory, _, _, link := setupGo2Presence(t)
	session := deployGo2Presence(t, s, factory)
	plan := strings.Replace(continuousCampaignYAML, "  - telemetry: true",
		"  - camera: \"*\"\n  - audio: \"*\"\n  - ros2: \"*\"\n  - telemetry: true", 1)
	if _, err := s.manager.DeployCampaign([]byte(plan)); err != nil {
		t.Fatal(err)
	}
	stop := s.StartContinuousCampaigns(t.Context())
	t.Cleanup(stop)
	id := waitForContinuousSession(t, s, "")
	const privateVideo = "private-go2-input"
	link.video <- unitree.VideoFrame{Received: time.Now(), AnnexB: []byte(privateVideo)}
	input := receiveInference(t, session.inputs)
	session.results <- inference.Result{Type: "prediction", SourceID: input.SourceID,
		Generation: input.Generation, FrameID: input.FrameID, Width: 640, Height: 360,
		Detections: []inference.Detection{{Label: "person", Score: .9, Box: [4]float64{64, 48, 192, 240}}}}
	waitForCampaignState(t, "private front camera detection", func() bool {
		events, err := s.Events(unitreeTestContext(), &agentpbv2.DataEventsRequest{AppId: detectionApp, Event: detectionEvent, Replay: true})
		return err == nil && bytes.Contains(events.GetEventsJson(), []byte("unitree:GO2TEST1:front"))
	})
	const publicEvent = "synthetic_light_state"
	if _, err := s.manager.RecordApplication("test.lamp", data.ApplicationRecord{Version: 1, Type: "event", Name: publicEvent}); err != nil {
		t.Fatal(err)
	}
	stop()
	queue, err := s.manager.EpisodesAwaitingUpload()
	if err != nil || len(queue) != 1 || queue[0].ID != id || queue[0].Trigger.CampaignName != "rolling" {
		t.Fatal("only the continuous recording should be queued", err)
	}
	check := func(path string, contents []byte) {
		t.Helper()
		for _, private := range []string{"unitree:", "GO2TEST1", "go2-front-people", "go2_standing_still", "go2_binding", privateVideo} {
			if strings.Contains(path, private) || bytes.Contains(contents, []byte(private)) {
				t.Fatalf("private Go2 data found in %s", path)
			}
		}
	}
	manifest, err := buildEpisodeManifest(queue[0])
	if err != nil {
		t.Fatal(err)
	}
	check("manifest", manifest.GetAttributesJson())
	sink := newFakeIngestServer()
	worker := newTestWorker(s.manager, startFakeIngest(t, sink))
	if dest := worker.destinationFor(data.Manifest{Trigger: data.EpisodeTrigger{CampaignName: "go2-front-people"}}); dest != (ingestDestination{}) {
		t.Fatal("live-only presence inherited a default upload destination")
	}
	if err := worker.runPass(t.Context()); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	gotLight := false
	for path, b := range sink.received {
		check(path, b)
		gotLight = gotLight || bytes.Contains(b, []byte(publicEvent))
	}
	if !gotLight || sink.commitCalls != 1 {
		t.Fatal("missing unrelated application record or upload")
	}
}

func (*watchRollingSources) Discover(context.Context) []data.Source {
	return []data.Source{{ID: "unitree:go2:front", Kind: "camera", Healthy: true}}
}

func (a *watchRollingSources) Start(_ context.Context, session data.CaptureSession, sources []data.Source) (runningDataCapture, error) {
	if session.ContinueOnSourceError {
		a.started <- sources
	}
	return nil, nil
}

func TestContinuousCampaignSkipsUnattendedGo2Camera(t *testing.T) {
	s, stop := continuousService(t, t.TempDir())
	adapter := &watchRollingSources{started: make(chan []data.Source, 1)}
	s.addAdapter(adapter)
	mustDeploy(t, s, strings.Replace(continuousCampaignYAML, "  - telemetry: true", "  - telemetry: true\n  - camera: \"*\"", 1))
	id := waitForContinuousSession(t, s, "")
	select {
	case sources := <-adapter.started:
		for _, source := range sources {
			if source.ID == "unitree:go2:front" {
				t.Fatal("camera requiring its pairing owner was passed to an unattended recorder")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not receive a rolling capture session")
	}
	stop()
	m, _, err := s.manager.Inspect(id, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, stats := range m.Sources {
		if strings.Contains(stats.Source.ID, "unitree:") || strings.Contains(stats.Source.Detail, "unitree:") {
			t.Fatal("paired camera appeared in an unrelated manifest")
		}
	}
}
