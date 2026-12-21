package services

import (
	"bufio"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/inference"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLiveDetectionsIncludeMotionAndEmptyPictures(t *testing.T) {
	service, factory, sender, _ := newInferenceTestService(t, false)
	session := receiveInference(t, factory.sessions)
	input := receiveInference(t, session.inputs)
	ctx := context.Background()
	read := func(cursor string, replay bool) ([]detectionFrame, string) {
		t.Helper()
		resp, err := service.Events(ctx, &agentpbv2.DataEventsRequest{AppId: "sh.wendy.campaign.*", Event: "detections", Cursor: cursor, Replay: replay})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(resp.Cursor, "detections-v1-") || resp.Gap || resp.Notifications {
			t.Fatalf("bad cursor: %+v", resp)
		}
		var out []detectionFrame
		if err := json.Unmarshal(resp.EventsJson, &out); err != nil || out == nil {
			t.Fatalf("results %s, %v", resp.EventsJson, err)
		}
		return out, resp.Cursor
	}
	empty, start := read("", false)
	if len(empty) != 0 {
		t.Fatal(empty)
	}
	frame := inference.Result{Type: "prediction", SourceID: input.SourceID, Generation: input.Generation, Width: 640, Height: 480, Engine: "tensorrt"}
	stale := frame
	stale.Generation++
	session.results <- stale
	for _, x := range []float64{64, 160} {
		frame.Detections = []inference.Detection{{Label: "person", Score: .99, Box: [4]float64{x, 48, x + 160, 360}}}
		session.results <- frame
	}
	receiveInference(t, sender.requests)
	frame.Detections = nil
	session.results <- frame
	var rows []detectionFrame
	var tail string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		rows, tail = read(start, false)
		if len(rows) >= 3 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d results", len(rows))
	}
	for i, r := range rows {
		a := r.Attributes
		if r.Sequence != uint64(i+1) || r.Name != "detections" || r.AppID != "sh.wendy.campaign.people-all-cameras" || r.ObservedAt.IsZero() || r.AgeMS < 0 || a.Width != 640 || a.Height != 480 || a.SourceID != input.SourceID || a.Engine != "tensorrt" || a.Revision == "" || len(a.Labels) != 1 || a.Labels[0] != "person" {
			t.Fatalf("result %d: %+v", i, r)
		}
	}
	first, second := rows[0].Attributes.Detections, rows[1].Attributes.Detections
	if len(first) != 1 || len(second) != 1 || first[0].BoxNorm == nil || second[0].BoxNorm == nil || first[0].BoxNorm[0] != .1 || second[0].BoxNorm[0] != .25 || second[0].BoxNorm[3] != .75 || second[0].Score != .99 {
		t.Fatalf("positions %v -> %v", first, second)
	}
	if last := rows[2].Attributes.Detections; last == nil || len(last) != 0 {
		t.Fatalf("missing empty result: %#v", last)
	}
	if r, next := read(tail, false); len(r) != 0 || next != tail {
		t.Fatalf("repeated results %v", r)
	}
	if r, _ := read("", true); len(r) != 3 {
		t.Fatalf("second reader saw %d results", len(r))
	}
	// The usual journal and notification queries still see the rising edge only.
	for _, notify := range []bool{false, true} {
		resp, err := service.Events(ctx, &agentpbv2.DataEventsRequest{NotificationsOnly: notify, Replay: true})
		if err != nil {
			t.Fatal(err)
		}
		var events []json.RawMessage
		if json.Unmarshal(resp.EventsJson, &events) != nil || len(events) != 1 || resp.Notifications != notify {
			t.Fatalf("unrelated journal changed: %s", resp.EventsJson)
		}
	}
	if _, err := service.CampaignDisarm(ctx, &agentpbv2.DataCampaignDisarmRequest{Name: "people-all-cameras"}); err != nil {
		t.Fatal(err)
	}
	resp, err := service.Events(ctx, &agentpbv2.DataEventsRequest{AppId: detectionApp, Event: detectionEvent, Cursor: tail})
	if err != nil || !resp.Gap || string(resp.EventsJson) != "[]" {
		t.Fatalf("retired results: %v %v", resp, err)
	}
}

func TestDetectionFeedBoundsAndIndependentReaders(t *testing.T) {
	var f detectionFeed
	c := data.Campaign{Name: "hall", Inference: &data.CampaignInference{Labels: []string{"person"}}}
	result := inference.Result{SourceID: "v4l2:/dev/video97", Width: 640, Height: 480}
	now := time.Now()
	_, start, _, _ := f.page("", false, now)
	for range detectionCapacity + 2 {
		f.publish(c, result, []data.PictureDetection{}, now)
	}
	rows, cursor, gap, err := f.page(start, false, now.Add(time.Second))
	if err != nil || !gap || len(rows) != detectionPage || rows[0].Sequence != 3 || rows[0].AgeMS != 1000 {
		t.Fatalf("expired cursor: %v %v %v", rows, gap, err)
	}
	if empty, _, missing, err := f.page("", false, now); err != nil || missing || len(empty) != 0 {
		t.Fatal("empty cursor must start at the tail")
	}
	for seq := rows[len(rows)-1].Sequence; seq < detectionCapacity+2; {
		page, next, jump, err := f.page(cursor, false, now)
		if jump || err != nil || len(page) == 0 || len(page) > detectionPage {
			t.Fatalf("page %v: %v %v", cursor, jump, err)
		}
		for _, frame := range page {
			seq++
			if frame.Sequence != seq {
				t.Fatalf("got %d, want %d", frame.Sequence, seq)
			}
		}
		cursor = next
	}
	c.Name = "porch"
	f.publish(c, result, nil, now)
	f.retire("hall", "")
	if p, _, missing, err := f.page(cursor, false, now); err != nil || !missing || len(p) != 1 || p[0].AppID != data.CampaignAppID("porch") {
		t.Fatalf("retired job: %+v, %v", p, err)
	}
	if p, _, missing, err := f.page(start, false, now.Add(detectionRetention)); err != nil || !missing || len(p) != 0 {
		t.Fatalf("retention: %+v, %v", p, err)
	}
	if _, _, _, err := f.page("wrong:0", true, now); status.Code(err) != codes.InvalidArgument {
		t.Fatal(err)
	}
	if _, _, _, err := f.page(f.epoch+":10000", false, now); status.Code(err) != codes.FailedPrecondition {
		t.Fatal(err)
	}
}

func TestDetectionFeedConcurrentReads(t *testing.T) {
	var f detectionFeed
	var wg sync.WaitGroup
	for _, name := range []string{"hall", "porch"} {
		wg.Go(func() {
			c := data.Campaign{Name: name, Inference: &data.CampaignInference{Labels: []string{"person"}}}
			for range 600 {
				f.publish(c, inference.Result{SourceID: "ipcamera:203"}, []data.PictureDetection{}, time.Now())
			}
			f.retire(name, "")
		})
	}
	for range 3 {
		wg.Go(func() {
			cursor := ""
			for range 150 {
				r, err := f.events(cursor, true, time.Now(), nil)
				if err != nil {
					t.Error(err)
					return
				}
				cursor = r.Cursor
			}
		})
	}
	wg.Wait()
}

func TestDetectionFeedUsesReceiptBeforeQueueAndRetiresOnlyFailedCamera(t *testing.T) {
	var f detectionFeed
	c := data.Campaign{Name: "hall", Inference: &data.CampaignInference{Labels: []string{"person"}}}
	now := time.Now()
	for _, result := range []inference.Result{
		{SourceID: "fresh", ReceivedAt: now},
		{SourceID: "delayed", ReceivedAt: now.Add(-9 * time.Second)},
		{SourceID: "expired", ReceivedAt: now.Add(-detectionRetention)},
		{SourceID: "offline", ReceivedAt: now},
	} {
		f.publish(c, result, []data.PictureDetection{}, now)
	}
	rows, cursor, _, err := f.page("", true, now)
	if err != nil || len(rows) != 3 || rows[1].AgeMS != 9000 {
		t.Fatalf("queued results: %+v, %v", rows, err)
	}
	f.retire(c.Name, "offline")
	rows, _, gap, err := f.page(cursor, false, now.Add(time.Second))
	if err != nil || !gap || len(rows) != 1 || rows[0].Attributes.SourceID != "fresh" || rows[0].AgeMS != 1000 {
		t.Fatalf("camera retirement: %+v, %v %v", rows, gap, err)
	}
}

func TestCampaignDetectionStoreRecordsPositionsAndClearWithoutFootage(t *testing.T) {
	service, factory, arming := newCampaignStateService(t, t.TempDir())
	yaml := strings.Replace(liveCampaignYAML, `camera: "*"`, "camera: \"*\"\n    capture: {store: detections}", 1)
	name := mustDeploy(t, service, strings.Replace(yaml, "after_trigger: 50ms", "after_trigger: 1h", 1)).GetName()
	session := receiveInference(t, factory.sessions)
	input := receiveInference(t, session.inputs)
	frame := inference.Result{
		Type: "prediction", SourceID: input.SourceID, Generation: input.Generation, Width: 640, Height: 480,
		Detections: []inference.Detection{
			{Label: "person", Score: .99, Box: [4]float64{64, 48, 224, 360}},
			{Label: "person", Score: .95, Box: [4]float64{320, 48, 480, 360}},
		},
	}
	session.results <- frame
	waitForCampaignState(t, "a metadata episode", func() bool {
		_, active := service.manager.ActiveSession(name)
		return active
	})
	manifest := service.manager.Status()
	if len(manifest.Sources) != 1 || manifest.Sources[0].Source.ID != "applications" || arming.armCount() != 0 {
		t.Fatalf("expected application records only: %+v, %d arms", manifest.Sources, arming.armCount())
	}
	// The second frame is inside the episode even with no pre-trigger samples.
	session.results <- frame
	frame.Detections = nil
	session.results <- frame
	// A later source error retires live positions without erasing history.
	session.results <- inference.Result{Type: "source_error", SourceID: input.SourceID, Generation: input.Generation, Error: "lost camera"}
	waitForCampaignState(t, "positions to be withdrawn", func() bool {
		rows, _, _, err := service.detections.page("", true, time.Now())
		return err == nil && len(rows) == 0
	})
	episode, err := service.stopCapture(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	file, _, err := service.manager.OpenFile(episode.Id, "events.jsonl", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	var located, cleared bool
	for scanner.Scan() {
		var line struct {
			Type       string              `json:"type"`
			Attributes detectionAttributes `json:"attributes"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		if line.Type != "prediction" || line.Attributes.SourceID != input.SourceID {
			continue
		}
		boxes := line.Attributes.Detections
		if len(boxes) == 2 && boxes[0].BoxNorm != nil && boxes[1].BoxNorm != nil && boxes[0].BoxNorm[0] == .1 && boxes[1].BoxNorm[0] == .5 {
			located = true
		}
		if located && boxes != nil && len(boxes) == 0 {
			cleared = true
		}
	}
	if err := scanner.Err(); err != nil || !cleared {
		t.Fatalf("episode positions=%t clear=%t: %v", located, cleared, err)
	}
}
