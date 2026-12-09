package services

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func sensorAdapterOf(t *testing.T, service *DataService) *sensorROS2DataAdapter {
	t.Helper()
	for _, adapter := range service.adapterSnapshot() {
		if sensor, ok := adapter.(*sensorROS2DataAdapter); ok {
			return sensor
		}
	}
	t.Fatal("the service has no sensor recorder")
	return nil
}

const sensorPreRollCampaignYAML = `version: 1
name: porch-alert
sources:
  - ros2: /sensorlink/porch/thermal
  - ros2: ros2:sensorlink:domain-0:/sensorlink/porch/temperature
  - ros2: /scan
capture:
  buffer: 2s
  drain: 0s
  after_trigger: 30ms
  triggers:
    - event: too_hot
upload: {when: wifi, destination: example-episodes}
export: {annotation: cvat}
`

// A campaign with a buffer arms the sensor topics it names, however it spells
// them, when it is deployed and again when the agent starts; a topic of an
// app is not the sensor recorder's to arm.
func TestCampaignArmsItsSensorSourcesForPreRoll(t *testing.T) {
	root := t.TempDir()
	armedTopics := func(service *DataService) map[string]bool {
		armed := sensorAdapterOf(t, service).armedFor("porch-alert")
		if armed == nil {
			return nil
		}
		armed.mu.Lock()
		defer armed.mu.Unlock()
		return armed.topics
	}
	check := func(when string, service *DataService) {
		t.Helper()
		waitUntil(t, "the sensor pre-roll is armed "+when, func() bool { return armedTopics(service) != nil })
		if topics := armedTopics(service); len(topics) != 2 || !topics[testThermalTopic] || !topics[testTemperatureTopic] {
			t.Fatalf("%s the armed topics are %v", when, topics)
		}
		if armed := sensorAdapterOf(t, service).armedFor("porch-alert"); armed.buffer != 2*time.Second {
			t.Fatalf("%s the ring keeps %s", when, armed.buffer)
		}
	}

	manager, err := data.NewManager(root)
	if err != nil {
		t.Fatal(err)
	}
	service := NewDataService(manager)
	bridge, _, _ := porchBridge(t)
	service.SetSensorBridge(bridge)
	deployed := mustDeploy(t, service, sensorPreRollCampaignYAML)
	check("on deploy", service)
	// Of the three sources only the app's topic keeps no buffer.
	var startAtTrigger string
	for _, warning := range deployed.GetWarnings() {
		if strings.Contains(warning, "start at the trigger") {
			startAtTrigger = warning
		}
	}
	if !strings.Contains(startAtTrigger, "ros2:/scan") || strings.Contains(startAtTrigger, "sensorlink") {
		t.Fatalf("deploy warnings %q, want only the app's topic said to start at the trigger", deployed.GetWarnings())
	}

	if _, err := service.CampaignDisarm(context.Background(), &agentpbv2.DataCampaignDisarmRequest{Name: "porch-alert"}); err != nil {
		t.Fatal(err)
	}
	if armedTopics(service) != nil {
		t.Fatal("a disarmed campaign still holds its sensor ring")
	}
	if _, err := service.CampaignArm(context.Background(), &agentpbv2.DataCampaignArmRequest{Name: "porch-alert"}); err != nil {
		t.Fatal(err)
	}
	check("when armed again", service)
	sensorAdapterOf(t, service).Disarm("porch-alert")

	// The bridge is handed to the service after the campaigns stored by an
	// earlier run were armed for their cameras.
	manager, err = data.NewManager(root)
	if err != nil {
		t.Fatal(err)
	}
	restarted := NewDataService(manager)
	restarted.ReconcileArming(context.Background())
	restarted.SetSensorBridge(bridge)
	check("after a restart", restarted)
	sensorAdapterOf(t, restarted).Disarm("porch-alert")
}

// The whole path, with the real bridge and the episode store: frames a paired
// sensor sent before its campaign triggered are in the episode's bag, and the
// manifest says how far before the trigger the recording reaches.
func TestCampaignEpisodeOpensWithItsSensorPreRoll(t *testing.T) {
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := NewDataService(manager)
	bridge, thermal, _ := porchBridge(t)
	service.SetSensorBridge(bridge)
	mustDeploy(t, service, `version: 1
name: porch-alert
sources:
  - ros2: /sensorlink/porch/thermal
capture:
  buffer: 2s
  drain: 0s
  after_trigger: 30ms
  triggers:
    - event: too_hot
upload: {when: wifi, destination: example-episodes}
export: {annotation: cvat}
`)
	adapter := sensorAdapterOf(t, service)
	waitUntil(t, "the sensor pre-roll is armed", func() bool { return adapter.armedFor("porch-alert") != nil })
	grid := make([]byte, 1536)
	for i := 0; i < 3; i++ {
		if !thermal.WriteFrame(&sensorlink.SensorFrame{Seq: uint32(i), Payload: grid}) {
			t.Fatal("a thermal frame was not turned into a message")
		}
		time.Sleep(20 * time.Millisecond)
	}
	episode, err := service.CampaignTrigger(context.Background(), &agentpbv2.DataCampaignTriggerRequest{Name: "porch-alert", Reason: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	manifest, _, err := manager.Inspect(episode.GetId(), false)
	for (errors.Is(err, os.ErrNotExist) || manager.Status() != nil) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		manifest, _, err = manager.Inspect(episode.GetId(), false)
	}
	if err != nil {
		t.Fatal(err)
	}
	var recorded *data.SourceStats
	for i := range manifest.Sources {
		if manifest.Sources[i].Source.ID == testThermalSourceID {
			recorded = &manifest.Sources[i]
		}
	}
	if recorded == nil {
		t.Fatalf("the manifest has no %s: %+v", testThermalSourceID, manifest.Sources)
	}
	if recorded.RequestedOffset != -(2*time.Second).Nanoseconds() || recorded.Count != 3 {
		t.Fatalf("requested offset %d, count %d", recorded.RequestedOffset, recorded.Count)
	}
	// The first frame was written at least 60 ms before the trigger and well
	// inside the 2 s buffer.
	if reach := time.Duration(-recorded.ActualOffset); reach < 60*time.Millisecond || reach > 2*time.Second {
		t.Fatalf("actual offset = %d: the recording reaches %s before the trigger", recorded.ActualOffset, reach)
	}
	if !strings.Contains(recorded.Source.Detail, "sensor pre-roll: requested 2s buffer, flushed 3 message(s) reaching ") {
		t.Fatalf("detail = %q", recorded.Source.Detail)
	}
	// The episode over, the campaign is armed for its next one.
	waitUntil(t, "the sensor pre-roll is armed again", func() bool { return adapter.armedFor("porch-alert") != nil })
	adapter.Disarm("porch-alert")
}

// The sensor recorder is the last to start. A recorder ahead of it that takes
// two seconds, as a camera waiting for its first frame may, costs the sensor
// none of its buffer: the recording opens a buffer before the trigger.
func TestCampaignSensorPreRollIsCountedFromTheTriggerNotFromTheRecordersStart(t *testing.T) {
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := NewDataService(manager)
	service.addAdapter(&slowStartAdapter{delay: 2 * time.Second, sources: []data.Source{
		{ID: "v4l2:/dev/video0", Kind: "camera", ClockDomain: "FAKE_NATIVE", Healthy: true, Detail: "front test camera"},
	}})
	bridge, thermal, _ := porchBridge(t)
	service.SetSensorBridge(bridge)
	mustDeploy(t, service, `version: 1
name: porch-alert
sources:
  - camera: front
  - ros2: /sensorlink/porch/thermal
capture:
  buffer: 1s
  drain: 0s
  after_trigger: 30ms
  triggers:
    - event: too_hot
upload: {when: wifi, destination: example-episodes}
export: {annotation: cvat}
`)
	adapter := sensorAdapterOf(t, service)
	waitUntil(t, "the sensor pre-roll is armed", func() bool { return adapter.armedFor("porch-alert") != nil })
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		grid := make([]byte, 1536)
		for seq := uint32(0); ; seq++ {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				thermal.WriteFrame(&sensorlink.SensorFrame{Seq: seq, Payload: grid})
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	time.Sleep(1200 * time.Millisecond)

	episode, err := service.CampaignTrigger(context.Background(), &agentpbv2.DataCampaignTriggerRequest{Name: "porch-alert", Reason: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	manifest, _, err := manager.Inspect(episode.GetId(), false)
	for (errors.Is(err, os.ErrNotExist) || manager.Status() != nil) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		manifest, _, err = manager.Inspect(episode.GetId(), false)
	}
	if err != nil {
		t.Fatal(err)
	}
	var recorded *data.SourceStats
	for i := range manifest.Sources {
		if manifest.Sources[i].Source.ID == testThermalSourceID {
			recorded = &manifest.Sources[i]
		}
	}
	if recorded == nil {
		t.Fatalf("the manifest has no %s: %+v", testThermalSourceID, manifest.Sources)
	}
	// A frame every 50 ms: the oldest one of the buffer arrived within a few
	// frames of a second before the trigger. Counted from the recorder's
	// start, it would be a second AFTER the trigger.
	if reach := time.Duration(-recorded.ActualOffset); reach < 700*time.Millisecond || reach > 1050*time.Millisecond {
		t.Fatalf("actual offset = %d: the recording reaches %s before the trigger, want the 1 s buffer", recorded.ActualOffset, reach)
	}
	if !strings.Contains(recorded.Source.Detail, "sensor pre-roll: requested 1s buffer, flushed ") || strings.Contains(recorded.Source.Detail, "shorter than requested") {
		t.Fatalf("detail = %q", recorded.Source.Detail)
	}
	waitUntil(t, "the sensor pre-roll is armed again", func() bool { return adapter.armedFor("porch-alert") != nil })
	adapter.Disarm("porch-alert")
}

// An episode a recorder ahead refuses to start leaves the campaign armed with
// a ring that ages again, not one held for a trigger that came to nothing.
func TestCampaignSensorPreRollIsLetGoWhenAnEarlierRecorderFailsToStart(t *testing.T) {
	manager, err := data.NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := NewDataService(manager)
	service.addAdapter(failingAdapter{})
	bridge, _, _ := porchBridge(t)
	service.SetSensorBridge(bridge)
	mustDeploy(t, service, `version: 1
name: porch-alert
sources:
  - ros2: /sensorlink/porch/thermal
capture:
  buffer: 2s
  drain: 0s
  after_trigger: 30ms
  triggers:
    - event: too_hot
upload: {when: wifi, destination: example-episodes}
export: {annotation: cvat}
`)
	adapter := sensorAdapterOf(t, service)
	waitUntil(t, "the sensor pre-roll is armed", func() bool { return adapter.armedFor("porch-alert") != nil })
	armed := adapter.armedFor("porch-alert")
	if _, err := service.CampaignTrigger(context.Background(), &agentpbv2.DataCampaignTriggerRequest{Name: "porch-alert", Reason: "manual"}); err == nil {
		t.Fatal("the episode started although a recorder refused")
	}
	armed.mu.Lock()
	held := armed.ring.held
	armed.mu.Unlock()
	if held || adapter.armedFor("porch-alert") != armed {
		t.Fatalf("after the failed start the ring is held: %v, and still the campaign's: %v", held, adapter.armedFor("porch-alert") == armed)
	}
	adapter.Disarm("porch-alert")
}
