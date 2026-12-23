package data

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestContinuousCampaignAllSources(t *testing.T) {
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	domain := ROS2DomainSourceID("rmw_fastrtps_cpp", 0)
	domain2 := ROS2DomainSourceID("rmw_cyclonedds_cpp", 42)
	bridge := ROS2TopicSourceID("sensorlink", 0, "/sensorlink/head/pose")
	const direct = "unitree:GO2:front"
	inventory := []Source{
		{ID: direct, Kind: "camera", Healthy: true},
		{ID: "audio:mic", Kind: "audio", Healthy: true},
		{ID: "audio:loopback", Kind: "audio", Healthy: true},
		{ID: "audio:missing", Kind: "audio", UnusableReason: "disconnected"},
		{ID: domain, Kind: "ros2", Healthy: true},
		{ID: domain + ":/rosout", Kind: "ros2", Healthy: true},
		{ID: domain2, Kind: "ros2", Healthy: true},
		{ID: bridge, Kind: "ros2", Healthy: true},
	}
	manager.SetSourceProvider(func(context.Context) []Source { return inventory })
	if slices.ContainsFunc(manager.Sources(t.Context()), func(s Source) bool { return s.ID == direct }) {
		t.Fatal("paired camera appeared in the general source inventory")
	}
	c := Campaign{Capture: CampaignCapture{Mode: CaptureModeContinuous}, Sources: []CampaignSource{
		{Camera: "*"}, {Audio: "*"}, {ROS2: "*"}, {Telemetry: true},
	}}
	ids, topics, _, absent, err := manager.ResolveCampaignSourcesDegrading(t.Context(), c)
	want := []string{"applications", "audio:loopback", "audio:mic", domain, domain2, bridge, "telemetry"}
	slices.Sort(want)
	if err != nil || !slices.Equal(ids, want) || !slices.Equal(topics, []string{"*"}) {
		t.Fatalf("sources %v, topics %v, error %v; want %v", ids, topics, err, want)
	}
	if len(absent) != 2 || absent[0].ID != "audio:missing" || absent[0].Healthy || !strings.Contains(absent[0].Detail, "disconnected") ||
		absent[1].ID != "camera:*" || absent[1].Healthy || strings.Contains(absent[1].Detail, direct) {
		t.Fatalf("unexpected unavailable sources: %+v", absent)
	}

	// The next segment sees a camera that was plugged in during this one.
	inventory = append(inventory, Source{ID: "v4l2:/dev/video2", Kind: "camera", Healthy: true})
	ids, _, _, _, err = manager.ResolveCampaignSourcesDegrading(t.Context(), c)
	if err != nil || !slices.Contains(ids, "v4l2:/dev/video2") {
		t.Fatalf("sources after hotplug %v, error %v", ids, err)
	}

	c.Sources = []CampaignSource{{Camera: direct}}
	ids, _, _, absent, err = manager.ResolveCampaignSourcesDegrading(t.Context(), c)
	if err == nil || slices.Contains(ids, direct) || len(absent) != 0 {
		t.Fatalf("explicit owner-only camera selected for continuous capture: %v, %+v, %v", ids, absent, err)
	}
}

func TestContinuousCampaignWithoutPeripherals(t *testing.T) {
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := Campaign{Capture: CampaignCapture{Mode: CaptureModeContinuous}, Sources: []CampaignSource{
		{Camera: "*"}, {Audio: "*"}, {ROS2: "*"}, {Telemetry: true},
	}}
	if err := manager.checkDeployableAudioSources(c); err != nil {
		t.Fatalf("audio wildcard deployment requires a connected microphone: %v", err)
	}
	ids, _, _, absent, err := manager.ResolveCampaignSourcesDegrading(t.Context(), c)
	if err != nil || !slices.Equal(ids, []string{"applications", "telemetry"}) || len(absent) != 3 {
		t.Fatalf("sources %v, absent %+v, error %v", ids, absent, err)
	}
	for i, id := range []string{"audio:*", "camera:*", "ros2:*"} {
		if absent[i].ID != id || absent[i].Healthy || absent[i].Detail == "" {
			t.Errorf("missing selector %s reported as %+v", id, absent[i])
		}
	}
	c.Capture.Mode = ""
	if _, _, _, _, err := manager.ResolveCampaignSourcesDegrading(t.Context(), c); err == nil {
		t.Fatal("triggered camera wildcard should still require a healthy unattended camera")
	}
}

func TestContinuousCampaignDisappearingSourceBeforeStart(t *testing.T) {
	manager, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manager.SetSourceProvider(func(context.Context) []Source {
		return []Source{{ID: "audio:missing", Kind: "audio", UnusableReason: "disconnected"}}
	})
	start, err := manager.Start(StartOptions{
		Sources:            []string{"telemetry", "applications", "v4l2:/dev/video9", "audio:missing"},
		ContinuousCampaign: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, stats := range start.Sources {
		switch stats.Source.ID {
		case "v4l2:/dev/video9", "audio:missing":
			if stats.Source.Healthy || stats.DropAccounting != DropAccountingSourceAbsent || stats.Source.Detail == "" {
				t.Errorf("unavailable source %+v", stats)
			}
		case "telemetry", "applications":
			if !stats.Source.Healthy || stats.DropAccounting == DropAccountingSourceAbsent {
				t.Errorf("healthy source %+v", stats)
			}
		default:
			t.Errorf("unexpected source %+v", stats)
		}
	}
	if len(start.Sources) != 4 {
		t.Fatalf("sources %+v", start.Sources)
	}
	_, err = manager.Stop(AdHocEpisodeKey)
	if err != nil {
		t.Fatal(err)
	}
}
